#!/usr/bin/env bash
# Records one OMP background-work fixture inside the isolated capture image.
#
# Usage: run-capture.sh <fixture> <key-env-file> <cache-output-dir>
#
# <key-env-file> holds only the dedicated, spend-limited provider key for the
# capture session (for example ANTHROPIC_API_KEY=...). Revoke or rotate it
# after the session. Nothing else from the host enters the container: no
# checkout, home directory, or other mount. OMP_CAPTURE_DOCKER_ROOT must
# name the provisioned capture daemon directory; see the fixture README.
# Review the exported JSONL before copying it into the checkout.
set -euo pipefail

fixture=${1:?fixture name, such as bash-complete}
key_env=${2:?path to the capture-only provider key env file}
output_dir=${3:?existing output directory on clem-cache, outside the checkout}
here=$(cd -P -- "$(dirname "$0")" && pwd)
fixtures=$(cd -P -- "$here/.." && pwd)
backend=$(cd -P -- "$here/../../../../../../../../.." && pwd)
checkout=$(cd -P -- "$backend/../.." && pwd)
cache_uuid=bdea9e5b-2aad-465b-bc28-9341cd97c078

on_capture_mount() {
	local path uuid
	path=$(realpath -e -- "$1") && uuid=$(findmnt -rn -o UUID --target "$path") && [[ $uuid == "$cache_uuid" ]]
}

[[ $fixture =~ ^[a-z0-9]+(-[a-z0-9]+)*$ ]] || { echo "invalid fixture name: $fixture" >&2; exit 2; }
steps="$fixtures/$fixture.steps.json"
[ -f "$steps" ] || { echo "no steps file $steps" >&2; exit 2; }

key_env=$(realpath -e -- "$key_env")
omp=$(realpath -e -- "$(command -v omp)")
cd -P -- "$output_dir"
output_dir=$PWD
on_capture_mount "$output_dir" || { echo "capture output must be on clem-cache ($cache_uuid): $output_dir" >&2; exit 2; }
case "$output_dir/" in
	"$checkout/"*) echo "capture output must be outside the checkout: $output_dir" >&2; exit 2 ;;
esac

capture_error() { echo "capture Docker: $*" >&2; exit 2; }

capture_root=${OMP_CAPTURE_DOCKER_ROOT:-}
[[ -n $capture_root ]] || capture_error 'set OMP_CAPTURE_DOCKER_ROOT; the default daemon is forbidden'
capture_root=$(realpath -e -- "$capture_root")
socket="$capture_root/docker.sock"
data_root="$capture_root/data"
case "$capture_root/" in
	"$checkout/"*) capture_error 'daemon storage must be outside the checkout' ;;
esac
[[ -S $socket && -d $data_root && -d $capture_root/exec && -d $capture_root/tmp ]] ||
	capture_error 'expected an isolated Unix socket and dedicated data, exec, and tmp directories'
require_capture_mount() {
	[[ ! -L $1 ]] && on_capture_mount "$1" ||
		capture_error "not on clem-cache ($cache_uuid) or is a symlink: $1"
	[[ ! -d $1 || -x $1 ]] || capture_error "cannot inspect storage directory: $1"
}
for path in "$capture_root" "$socket" "$data_root" "$capture_root/exec" "$capture_root/tmp"; do
	require_capture_mount "$path"
done
for storage in buildkit overlay2 containers image containerd containerd/daemon; do
	path="$data_root/$storage"
	if [[ -e $path || -L $path ]]; then require_capture_mount "$path"; fi
done
socket_owner=$(stat -Lc '%d:%i' -- "$socket")
docker_host="unix://$socket"

capture_docker() (
	unset DOCKER_CONTEXT DOCKER_HOST DOCKER_TLS DOCKER_TLS_VERIFY DOCKER_CERT_PATH DOCKER_API_VERSION
	unset DOCKER_CUSTOM_HEADERS BUILDX_BUILDER BUILDX_CONFIG BUILDKIT_HOST
	[[ $(stat -Lc '%d:%i' -- "$socket") == "$socket_owner" ]] || capture_error 'the verified daemon socket changed'
	export DOCKER_CONFIG="$output_dir/$scratch/docker"
	export BUILDX_CONFIG="$DOCKER_CONFIG/buildx"
	exec docker --config "$DOCKER_CONFIG" --host "$docker_host" "$@"
)

umask 077
scratch=$(mktemp -d .omp-capture-XXXXXX)
ctx="$output_dir/$scratch/build"
container=
artifact="$fixture.jsonl.unreviewed"
cleanup() {
	local status=$? remove_status=0
	if [[ -n $container ]]; then
		capture_docker rm --force "$container" >/dev/null || remove_status=$?
	fi
	rm -rf -- "$scratch"
	exit "$((status != 0 ? status : remove_status))"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

export TMPDIR="$output_dir/$scratch" GOTMPDIR="$output_dir/$scratch"
export GOCACHE="$TMPDIR/go-build" GOMODCACHE="$TMPDIR/go-mod"
mkdir -p -- "$scratch/docker/buildx"
capture_docker info --format '{{json .}}' | python3 -c '
import json, sys
info = json.load(sys.stdin)
ok = (
    info.get("DockerRootDir") == sys.argv[1]
    and info.get("Driver") == "overlay2"
    and "com.kandev.omp-capture=isolated-overlay2-v1" in (info.get("Labels") or [])
    and not any("snapshotter" in str(item) for pair in info.get("DriverStatus") or [] for item in pair)
)
if not ok:
    sys.exit("capture Docker: daemon is not the provisioned cache-backed overlay2 engine")
' "$data_root"
# A clean client config plus the built-in docker driver binds BuildKit and its
# cache to this Engine, not to an inherited context, container, or remote node.
builder=$(capture_docker buildx inspect default)
[[ $(awk '$1 == "Driver:" {print $2}' <<<"$builder") == docker ]] ||
	capture_error 'the default builder on the isolated endpoint must use the docker driver'
endpoint=$(awk '$1 == "Endpoint:" {print $2}' <<<"$builder")
[[ $endpoint == default || $endpoint == "$docker_host" ]] ||
	capture_error 'builder endpoint is not the verified daemon'

mkdir -- "$ctx"

cp "$here"/Dockerfile "$here"/config.yml "$here"/kandev-capture.ts "$ctx"/
cp -r "$here"/agents "$ctx"/agents
mkdir "$ctx"/steps
cp "$fixtures"/*.steps.json "$ctx"/steps/
cp "$omp" "$ctx"/omp
(
	cd "$backend"
	XDG_CONFIG_HOME="$TMPDIR/go-config" CGO_ENABLED=0 GOOS=linux GOARCH=amd64 \
		go build -trimpath -o "$ctx"/acpdbg ./cmd/acpdbg
)
# Fixture-specific OMP settings (settings.omp_config) become a one-process
# --config overlay. JSON is valid YAML.
python3 -c 'import json,sys; print(json.dumps(json.load(open(sys.argv[1])).get("settings",{}).get("omp_config",{})))' \
	"$steps" >"$ctx"/overlay.yml

omp_version=$("$ctx"/omp --version)
[ "$omp_version" = "omp/19.0.0" ] || { echo "capture requires omp/19.0.0, found $omp_version" >&2; exit 2; }

# Keep this fixture's overlay pinned even if another capture builds concurrently.
capture_docker buildx build --builder default --load --quiet --iidfile "$scratch/image-id" "$ctx"
image=$(<"$scratch/image-id")
[[ $image =~ ^sha256:[0-9a-f]{64}$ ]] || capture_error 'build did not produce an immutable image ID'
image=$(capture_docker image inspect --format '{{.Id}}' "$image")
[[ $image =~ ^sha256:[0-9a-f]{64}$ ]] || capture_error 'image is not loaded on the verified daemon'

timeout=$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1])).get("metadata",{}).get("acpdbg_timeout","30s"))' "$steps")
container=$(capture_docker create --env-file "$key_env" \
	--env "KANDEV_CAPTURE_STEPS=/opt/capture/steps/$fixture.steps.json" \
	--cap-drop ALL --security-opt no-new-privileges --pids-limit 512 \
	"$image" acpdbg script --steps "/opt/capture/steps/$fixture.steps.json" \
	--scratch /capture --workdir /work --timeout "$timeout" --stderr \
	--file "/out/$fixture.jsonl" \
	--exec "omp acp --config /opt/capture/overlay.yml -e /opt/capture/kandev-capture.ts")
status=0
capture_docker start --attach "$container" || status=$?
capture_docker cp "$container:/out/$fixture.jsonl" "$scratch/export.jsonl"
chmod 600 "$scratch/export.jsonl"

# Only a same-filesystem rename can publish a complete export. Never fall
# back to copying, and leave the previous artifact intact on failure.
python3 -c 'import os,sys; os.replace(sys.argv[1], sys.argv[2])' "$scratch/export.jsonl" "$artifact"
echo "recorded $output_dir/$artifact (exit $status); review before copying into the checkout"
exit "$status"

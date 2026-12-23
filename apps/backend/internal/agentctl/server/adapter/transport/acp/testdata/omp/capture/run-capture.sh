#!/usr/bin/env bash
# Records OMP background-work fixtures inside the isolated capture image.
#
# Usage: run-capture.sh <fixture|all> <key-env-file|rehearse> <cache-output-dir>
#
# <key-env-file> holds one line, ANTHROPIC_API_KEY=<key>, for the dedicated,
# spend-limited provider key of the capture session. Revoke or rotate it
# after the session. Nothing else from the host enters the container: no
# checkout, home directory, or other mount. OMP_CAPTURE_DOCKER_ROOT must
# name the provisioned capture daemon directory; see the fixture README.
#
# Every selected fixture is first rehearsed in the image with no key and no
# network, so a setup problem costs no model request. "rehearse" instead of a
# key file stops there. "all" skips fixtures that already have a recording in
# the output directory, and the run stops at the first failed fixture.
#
# A successful capture is published as <fixture>.jsonl.unreviewed. A failed
# one is published as <fixture>.jsonl.failed for diagnosis only. Review the
# exported JSONL before copying it into the checkout.
set -euo pipefail

selection=${1:?fixture name, such as bash-complete, or all}
key_env=${2:?path to the capture-only provider key env file, or rehearse}
output_dir=${3:?existing output directory on clem-cache, outside the checkout}
here=$(cd -P -- "$(dirname "$0")" && pwd)
fixtures=$(cd -P -- "$here/.." && pwd)
checkout=$(cd -P -- "$here/../../../../../../../../../../.." && pwd)
cache_uuid=bdea9e5b-2aad-465b-bc28-9341cd97c078

on_capture_mount() {
	local path uuid
	path=$(realpath -e -- "$1") && uuid=$(findmnt -rn -o UUID --target "$path") && [[ $uuid == "$cache_uuid" ]]
}

names=("$selection")
if [[ $selection == all ]]; then
	names=("$fixtures"/*.steps.json)
	names=("${names[@]##*/}")
	names=("${names[@]%.steps.json}")
fi
for name in "${names[@]}"; do
	[[ $name =~ ^[a-z0-9]+(-[a-z0-9]+)*$ ]] || { echo "invalid fixture name: $name" >&2; exit 2; }
	[[ -f $fixtures/$name.steps.json ]] || { echo "no steps file for $name" >&2; exit 2; }
done

if [[ $key_env != rehearse ]]; then
	key_env=$(realpath -e -- "$key_env")
	on_capture_mount "$key_env" || { echo "the key file must be on clem-cache ($cache_uuid): $key_env" >&2; exit 2; }
	python3 "$here/check-key.py" file "$key_env"
fi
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
python3 "$here/verify-daemon-storage.py" tree "$capture_root"
python3 "$here/verify-daemon-storage.py" peer "$capture_root"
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
remove_container() {
	local id=$container
	container=
	[[ -z $id ]] || capture_docker rm --force "$id" >/dev/null
}
cleanup() {
	local status=$? remove_status=0
	remove_container || remove_status=$?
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

bash "$here/stage-context.sh" "$ctx"

# Keep the image pinned even if another capture builds concurrently.
capture_docker buildx build --builder default --load --quiet --iidfile "$scratch/image-id" "$ctx"
image=$(<"$scratch/image-id")
[[ $image =~ ^sha256:[0-9a-f]{64}$ ]] || capture_error 'build did not produce an immutable image ID'
image=$(capture_docker image inspect --format '{{.Id}}' "$image")
[[ $image =~ ^sha256:[0-9a-f]{64}$ ]] || capture_error 'image is not loaded on the verified daemon'

create_container() { # <docker options...> -- <capture-case.sh arguments...>
	local options=()
	while [[ $1 != -- ]]; do options+=("$1"); shift; done
	shift
	container=$(capture_docker create "${options[@]}" \
		--cap-drop ALL --security-opt no-new-privileges --pids-limit 512 \
		"$image" bash /opt/capture/capture-case.sh "$@")
}

for name in "${names[@]}"; do
	create_container --network none -- "$name" rehearse
	capture_docker start --attach "$container" || { echo "rehearsal failed: $name" >&2; exit 1; }
	remove_container
	echo "rehearsed $name"
done
[[ $key_env != rehearse ]] || exit 0

for name in "${names[@]}"; do
	if [[ $selection == all && -f $name.jsonl.unreviewed ]]; then
		echo "skipped $name: $output_dir/$name.jsonl.unreviewed exists"
		continue
	fi
	create_container --env-file "$key_env" -- "$name"
	status=0
	capture_docker start --attach "$container" || status=$?
	capture_docker cp "$container:/out/$name.jsonl" "$scratch/export.jsonl"
	remove_container
	chmod 600 "$scratch/export.jsonl"
	# The capture runs as root; its result belongs to the directory's owner.
	chown --reference=. -- "$scratch/export.jsonl"
	python3 "$here/check-key.py" absent "$key_env" "$scratch/export.jsonl"

	# Only a same-filesystem rename can publish a complete export. Never fall
	# back to copying, and leave the previous artifact intact on failure.
	artifact="$name.jsonl.unreviewed"
	((status == 0)) || artifact="$name.jsonl.failed"
	python3 -c 'import os,sys; os.replace(sys.argv[1], sys.argv[2])' "$scratch/export.jsonl" "$artifact"
	if ((status != 0)); then
		echo "capture failed: $name (exit $status); diagnostic trace, not a recording: $output_dir/$artifact" >&2
		exit "$status"
	fi
	echo "recorded $output_dir/$artifact; review before copying into the checkout"
done

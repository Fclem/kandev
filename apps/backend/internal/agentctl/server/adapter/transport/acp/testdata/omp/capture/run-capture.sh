#!/usr/bin/env bash
# Records one OMP background-work fixture inside the isolated capture image.
#
# Usage: run-capture.sh <fixture> <key-env-file> <cache-output-dir>
#
# <key-env-file> holds only the dedicated, spend-limited provider key for the
# capture session (for example ANTHROPIC_API_KEY=...). Revoke or rotate it
# after the session. Nothing else from the host enters the container: no
# checkout, home directory, or other mount. Use an isolated Docker daemon
# with cache-backed storage. Review the exported JSONL before copying it into
# the checkout.
set -euo pipefail

fixture=${1:?fixture name, such as bash-complete}
key_env=${2:?path to the capture-only provider key env file}
output_dir=${3:?existing output directory on /dev/sdd, outside the checkout}
here=$(cd -P -- "$(dirname "$0")" && pwd)
fixtures=$(cd -P -- "$here/.." && pwd)
backend=$(cd -P -- "$here/../../../../../../../../.." && pwd)
checkout=$(cd -P -- "$backend/../.." && pwd)
[[ $fixture =~ ^[a-z0-9]+(-[a-z0-9]+)*$ ]] || { echo "invalid fixture name: $fixture" >&2; exit 2; }
steps="$fixtures/$fixture.steps.json"
[ -f "$steps" ] || { echo "no steps file $steps" >&2; exit 2; }

key_env=$(realpath -e -- "$key_env")
omp=$(realpath -e -- "$(command -v omp)")
cd -P -- "$output_dir"
output_dir=$PWD
source_device=$(findmnt -rn -o SOURCE --target .)
[[ $source_device =~ ^/dev/sdd[0-9]*(\[.*\])?$ ]] || { echo "capture output must be on /dev/sdd: $output_dir ($source_device)" >&2; exit 2; }
case "$output_dir/" in
	"$checkout/"*) echo "capture output must be outside the checkout: $output_dir" >&2; exit 2 ;;
esac

umask 077
scratch=$(mktemp -d .omp-capture-XXXXXX)
ctx="$output_dir/$scratch/build"
container=
artifact="$fixture.jsonl.unreviewed"
cleanup() {
	local status=$? remove_status=0
	if [[ -n $container ]]; then
		docker rm --force "$container" >/dev/null || remove_status=$?
	fi
	rm -rf -- "$scratch"
	exit "$((status != 0 ? status : remove_status))"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

export TMPDIR="$output_dir/$scratch" GOTMPDIR="$output_dir/$scratch"
export GOCACHE="$TMPDIR/go-build" GOMODCACHE="$TMPDIR/go-mod"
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
image=$(docker build --quiet "$ctx")

timeout=$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1])).get("metadata",{}).get("acpdbg_timeout","30s"))' "$steps")
container=$(docker create --env-file "$key_env" \
	--env "KANDEV_CAPTURE_STEPS=/opt/capture/steps/$fixture.steps.json" \
	--cap-drop ALL --security-opt no-new-privileges --pids-limit 512 \
	"$image" acpdbg script --steps "/opt/capture/steps/$fixture.steps.json" \
	--scratch /capture --workdir /work --timeout "$timeout" --stderr \
	--file "/out/$fixture.jsonl" \
	--exec "omp acp --config /opt/capture/overlay.yml -e /opt/capture/kandev-capture.ts")
status=0
docker start --attach "$container" || status=$?
docker cp "$container:/out/$fixture.jsonl" "$scratch/export.jsonl"
chmod 600 "$scratch/export.jsonl"

# Only a same-filesystem rename can publish a complete export. Never fall
# back to copying, and leave the previous artifact intact on failure.
python3 -c 'import os,sys; os.replace(sys.argv[1], sys.argv[2])' "$scratch/export.jsonl" "$artifact"
echo "recorded $output_dir/$artifact (exit $status); review before copying into the checkout"
exit "$status"

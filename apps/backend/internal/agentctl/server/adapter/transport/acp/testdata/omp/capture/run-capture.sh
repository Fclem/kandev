#!/usr/bin/env bash
# Records one OMP background-work fixture inside the isolated capture image.
#
# Usage: run-capture.sh <fixture> <key-env-file>
#
# <key-env-file> holds only the dedicated, spend-limited provider key for the
# capture session (for example ANTHROPIC_API_KEY=...). Revoke or rotate it
# after the session. Nothing else from the host enters the container: no
# checkout, home directory, or other mount. The recorded JSONL is copied out
# with `docker cp` and must be reviewed for secrets and host paths before it
# is committed.
set -euo pipefail

fixture=${1:?fixture name, such as bash-complete}
key_env=${2:?path to the capture-only provider key env file}
here=$(cd "$(dirname "$0")" && pwd)
fixtures=$(cd "$here/.." && pwd)
backend=$(cd "$here/../../../../../../../../.." && pwd)
steps="$fixtures/$fixture.steps.json"
[ -f "$steps" ] || { echo "no steps file $steps" >&2; exit 2; }

scratch_root=${TMPDIR:-$HOME/.cache/tmp}
ctx=$(mktemp -d "$scratch_root/omp-capture-XXXXXX")
container=
staged=
cleanup() {
	local status=$? remove_status=0
	if [[ -n $container ]]; then
		docker rm --force "$container" >/dev/null || remove_status=$?
	fi
	if [[ -n $staged ]]; then
		rm -f -- "$staged"
	fi
	rm -rf -- "$ctx"
	exit "$((status != 0 ? status : remove_status))"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

cp "$here"/Dockerfile "$here"/config.yml "$here"/kandev-capture.ts "$ctx"/
cp -r "$here"/agents "$ctx"/agents
mkdir "$ctx"/steps
cp "$fixtures"/*.steps.json "$ctx"/steps/
cp "$(command -v omp)" "$ctx"/omp
(cd "$backend" && CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o "$ctx"/acpdbg ./cmd/acpdbg)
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
docker cp "$container:/out/$fixture.jsonl" "$ctx/export.jsonl"

# Stage the output on its destination filesystem so publication is an atomic
# replacement, even when the capture scratch and checkout are on different drives.
artifact="$fixtures/$fixture.jsonl.unreviewed"
staged=$(mktemp "$fixtures/.$fixture.jsonl.XXXXXX")
cp "$ctx/export.jsonl" "$staged"
python3 -c 'import os,sys; os.replace(sys.argv[1], sys.argv[2])' "$staged" "$artifact"
echo "recorded $artifact (exit $status); review before renaming to $fixture.jsonl"
exit "$status"

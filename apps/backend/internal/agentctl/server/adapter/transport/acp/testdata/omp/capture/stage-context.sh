#!/usr/bin/env bash
# Stages the capture sandbox's files: the installed omp, acpdbg, the capture
# extension and settings, and every steps file. Stops on any other OMP version
# or an invalid steps file.
#
# Usage: stage-context.sh <new directory>
#
# TMPDIR, GOTMPDIR, GOCACHE, and GOMODCACHE must be on the cache drive.
set -euo pipefail

ctx=${1:?new directory}
here=$(cd -P -- "$(dirname "$0")" && pwd)
fixtures=$(cd -P -- "$here/.." && pwd)
backend=$(cd -P -- "$here/../../../../../../../../.." && pwd)
want=$(<"$here/OMP_VERSION")
omp=$(command -v omp) || { echo 'omp is not on PATH' >&2; exit 2; }

mkdir -- "$ctx" "$ctx/bin" "$ctx/steps"
cp -- "$(realpath -e -- "$omp")" "$ctx/bin/omp"
# OMP writes logs and native modules to its home directory, even here.
mkdir -- "$TMPDIR/omp-home"
found=$(env -i "PATH=$PATH" "HOME=$TMPDIR/omp-home" "TMPDIR=$TMPDIR" "$ctx/bin/omp" --version)
[[ $found == "omp/$want" ]] || { echo "capture requires omp/$want, found $found" >&2; exit 2; }

cp -- "$here"/{Dockerfile,OMP_VERSION,config.yml,client-capabilities.json,capture-case.sh,kandev-capture.ts,rehearse.ts,rehearse.steps.json} "$ctx"/
cp -r -- "$here/agents" "$ctx/agents"
cp -- "$fixtures"/*.steps.json "$ctx/steps/"

# The build may run as root in another user's checkout, where Git refuses to
# report the revision.
(
	cd "$backend"
	XDG_CONFIG_HOME="$TMPDIR/go-config" CGO_ENABLED=0 GOOS=linux GOARCH=amd64 \
		go build -trimpath -buildvcs=false -modcacherw -o "$ctx/bin/acpdbg" ./cmd/acpdbg
)
for steps in "$ctx"/steps/*.steps.json "$ctx/rehearse.steps.json"; do
	"$ctx/bin/acpdbg" script --steps "$steps" --check
done
python3 - "$want" "$ctx"/steps/*.steps.json <<'PY'
import json, sys
want, *paths = sys.argv[1:]
for path in paths:
    found = json.load(open(path))["settings"]["omp_version"]
    if found != want:
        sys.exit(f"{path} is for OMP {found}, not {want}")
PY

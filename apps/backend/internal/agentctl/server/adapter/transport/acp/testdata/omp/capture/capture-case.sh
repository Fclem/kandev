#!/usr/bin/env bash
# Runs one fixture inside the capture sandbox. The container and the host
# rehearsal both use it, so a rehearsal starts OMP with the capture's own
# command line.
#
# Usage: capture-case.sh <fixture> [rehearse]
#
# "rehearse" sends no prompt. It checks the settings, the extension, and every
# guard decision for the fixture, and needs no provider key or network.
set -euo pipefail

fixture=${1:?fixture name}
mode=${2:-capture}
here=/opt/capture
export KANDEV_CAPTURE_STEPS="$here/steps/$fixture.steps.json" KANDEV_CAPTURE_CONFIG="$here/config.yml"

steps=$KANDEV_CAPTURE_STEPS
read -r timeout tools < <(python3 -c '
import json, sys
steps = json.load(open(sys.argv[1]))
print(steps["metadata"]["acpdbg_timeout"], ",".join(steps["settings"]["guard"]["tools"]))
' "$steps")
omp=(omp acp --config "$here/config.yml" --tools "$tools" --trusted-extension "$here/kandev-capture.ts"
	--no-skills --no-rules --no-context-files --no-title)

case $mode in
capture) ;;
rehearse)
	export KANDEV_CAPTURE_REHEARSAL=1
	steps="$here/rehearse.steps.json"
	timeout=90s
	omp+=(--trusted-extension "$here/rehearse.ts")
	# The commands the fixtures run, and the Python that OMP's eval kernel needs.
	python3 -c 'import sys; sys.exit(sys.version_info < (3, 9))'
	[[ $(head -c 12 /dev/urandom | od -An -tx1 | tr -d ' \n') =~ ^[0-9a-f]{24}$ ]]
	;;
*) echo "unknown mode: $mode" >&2; exit 2 ;;
esac

exec acpdbg script --steps "$steps" --agent-version "$(<"$here/OMP_VERSION")" --scratch /capture --workdir /work \
	--timeout "$timeout" --stderr --file "/out/$fixture.jsonl" \
	--client-capabilities "$(<"$here/client-capabilities.json")" --exec "${omp[*]}"

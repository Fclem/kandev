#!/usr/bin/env bash
# Rehearses every fixture on this host without Docker, a provider key, or a
# network: steps files, OMP version, settings, active tools, extension loading,
# agent definitions, and guard decisions. It sends no prompt.
#
# Usage: rehearse.sh [fixture...]
#
# It runs the installed omp in a bubblewrap sandbox with an empty home
# directory. It proves nothing about the container image; run-capture.sh
# repeats the same rehearsal there.
set -euo pipefail

here=$(cd -P -- "$(dirname "$0")" && pwd)
cache_uuid=bdea9e5b-2aad-465b-bc28-9341cd97c078
base=$(realpath -e -- "$HOME/.cache/tmp")
[[ $(findmnt -rn -o UUID --target "$base") == "$cache_uuid" ]] || { echo "not on clem-cache ($cache_uuid): $base" >&2; exit 2; }
for var in GOCACHE GOMODCACHE; do
	dir=$(realpath -m -- "$(go env "$var")")
	existing=$dir
	while [[ ! -e $existing ]]; do existing=$(dirname -- "$existing"); done
	[[ $(findmnt -rn -o UUID --target "$existing") == "$cache_uuid" ]] || { echo "$var is not on clem-cache ($cache_uuid): $dir" >&2; exit 2; }
	export "$var=$dir"
done

scratch=$(mktemp -d "$base/omp-rehearse-XXXXXX")
trap 'rm -rf -- "$scratch"' EXIT
export TMPDIR="$scratch/tmp" GOTMPDIR="$scratch/tmp"
mkdir -- "$TMPDIR"
bash "$here/stage-context.sh" "$scratch/context"

if (($# == 0)); then
	set -- "$scratch"/context/steps/*.steps.json
fi
for fixture; do
	fixture=$(basename -- "$fixture" .steps.json)
	[[ -f $scratch/context/steps/$fixture.steps.json ]] || { echo "no fixture $fixture" >&2; exit 2; }
	box="$scratch/$fixture"
	mkdir -p -- "$box"/{home/agent,capture,out,work,tmp}
	cp -r -- "$scratch/context/agents" "$box/home/agent/agents"
	bwrap --unshare-all --die-with-parent --new-session --tmpfs / \
		--ro-bind /usr /usr --symlink usr/bin /bin --symlink usr/lib /lib --symlink usr/lib64 /lib64 \
		--proc /proc --dev /dev --ro-bind "$scratch/context" /opt/capture \
		--bind "$box/home" /home/capture --bind "$box/capture" /capture --bind "$box/out" /out \
		--bind "$box/work" /work --bind "$box/tmp" /tmp --chdir /work \
		--clearenv --setenv HOME /home/capture --setenv PATH /opt/capture/bin:/usr/bin \
		--setenv PI_CODING_AGENT_DIR /home/capture/agent \
		bash /opt/capture/capture-case.sh "$fixture" rehearse >"$box/log" 2>&1 ||
		{ cat -- "$box/log" >&2; echo "rehearsal failed: $fixture" >&2; exit 1; }
	python3 - "$fixture" "$box/capture/session-ok" <<'PY'
import json, sys
session = json.load(open(sys.argv[2]))
size = session["system_prompt_chars"] + len(json.dumps(session["tools"]))
print(f"rehearsed {sys.argv[1]}: tools {', '.join(tool['name'] for tool in session['tools'])}; {size} characters of system prompt and tool definitions")
PY
done

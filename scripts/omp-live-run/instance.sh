#!/usr/bin/env bash
# Prepares, starts and stops the disposable Kandev instance for one real OMP
# 19.8.11 run. Needs no root and no Docker, and never touches another instance.
#
# Usage: instance.sh setup | start rehearsal|live | stop
#
# Everything lives in ~/.cache/omp6131 on the cache drive:
#   src       clone of COMMIT with the web dependencies installed
#   bin       the OMP copy and the PATH that Kandev gets
#   box       OMP's sandbox home and temp directory
#   instance  Kandev's home and database, removed by stop
#   results   raw logs, screenshots and observations
#
# setup needs `pnpm install` in src/apps and `make -C apps/backend build` first.
set -euo pipefail

COMMIT=86e9b06170a1b883e6943e00c688c3295096567c
OMP_SHA256=9cd33b371410ebbffb362b85fe7243161371a7c3810ce663a2216bc57e8e1936
PROVIDER_PORT=48912
here=$(cd -P -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
run=$(realpath -e -- "$HOME/.cache/omp6131")
[[ $(findmnt -rn -o UUID --target "$run") == bdea9e5b-2aad-465b-bc28-9341cd97c078 ]] || { echo "not on the cache drive: $run" >&2; exit 2; }
src="$run/src"
control=(node "$src/scripts/kdev-control.mjs")
name=(--instance omp-live)
export TMPDIR="$run/tmp" GOTMPDIR="$run/tmp" GOCACHE="$HOME/.kandev/cache/go-build" GOMODCACHE="$HOME/.cache/go-mod"
export PLAYWRIGHT_BROWSERS_PATH="$HOME/.local/share/ms-playwright" npm_config_cache="$HOME/.cache/npm"

setup() {
	[[ $(git -C "$src" rev-parse HEAD) == "$COMMIT" ]] || { echo "src is not at $COMMIT" >&2; exit 2; }
	mkdir -p -- "$run"/{bin,tmp,instance,results}
	# Launch scripts only: keep the instance on the cache drive and on loopback.
	git -C "$src" checkout -q -- scripts/dev-isolated scripts/kdev-control.mjs apps/web/package.json
	sed -i "s#\"/tmp/kandev-iso-#\"$run/instance/kandev-iso-#; s#^  HOME=\"\$HOME_ISO\" \\\\#  HOME=\"\$HOME_ISO\" TMPDIR=\"$run/tmp\" KANDEV_SERVER_HOST=127.0.0.1 \\\\#" "$src/scripts/dev-isolated"
	sed -i "s#/^\\\\/tmp\\\\/kandev-iso-#/^${run//\//\\\\/}\\\\/instance\\\\/kandev-iso-#" "$src/scripts/kdev-control.mjs"
	sed -i 's#"vite --host 0.0.0.0"#"vite --host 127.0.0.1"#' "$src/apps/web/package.json"
	git -C "$src" diff --stat
	[[ $(git -C "$src" diff --numstat -- scripts apps/web/package.json | awk '{n += $1} END {print n}') == 4 ]] || { echo "the launch scripts were not adapted as expected" >&2; exit 1; }
	install -m 755 -- "$here/omp" "$run/bin/omp"
	printf 'omp:x:%s:%s::/home/omp:/bin/bash\n' "$(id -u)" "$(id -g)" >"$run/bin/passwd"
	for tool in node pnpm go; do ln -sfn -- "$(command -v "$tool")" "$run/bin/$tool"; done
}

start() {
	local mode=${1-}
	[[ $mode == rehearsal || $mode == live ]] || { echo "usage: instance.sh start rehearsal|live" >&2; exit 2; }
	[[ $(sha256sum <"$run/bin/omp-19.8.11") == "$OMP_SHA256  -" ]] || { echo "the OMP copy changed" >&2; exit 1; }
	cmp -s -- "$here/omp" "$run/bin/omp" || { echo "run setup again: the sandbox script changed" >&2; exit 1; }
	[[ $mode == rehearsal ]] || "$run/bin/omp" check-key || exit 1
	[[ $("$run/bin/omp" --version) == omp/19.8.11 ]] || { echo "not OMP 19.8.11" >&2; exit 1; }
	rm -rf -- "$run/box"
	mkdir -p -- "$run/box/tmp" "$run/box/seed/.omp/agent"
	cp -r -- "$here/omp-home/." "$run/box/seed/.omp/agent/"
	if [[ $mode == rehearsal ]]; then
		printf 'providers:\n  anthropic:\n    baseUrl: http://127.0.0.1:%s\n' "$PROVIDER_PORT" >"$run/box/seed/.omp/agent/models.yml"
		: >"$run/box/requests.jsonl"
		setsid python3 "$here/scripted-provider.py" "$PROVIDER_PORT" "$run/box/requests.jsonl" >"$run/box/provider.log" 2>&1 </dev/null &
		echo $! >"$run/box/provider.pid"
	fi
	cp -r -- "$run/box/seed" "$run/box/home"
	echo "$mode" >"$run/mode"
	PATH="$run/bin:/usr/local/bin:/usr/bin:/bin" "${control[@]}" start --isolated "${name[@]}"
}

# Searches everything the run wrote for the key's value and prints only file names.
scan_for_key() {
	python3 - "$run" "$HOME/.cache/omp-run/key.env" "$HOME/.cache/kdev-control" <<'PY'
import os, sys
run, key_file, control = sys.argv[1:]
key = open(key_file, "rb").read().strip().split(b"=", 1)[1]
found = 0
for root in [os.path.join(run, name) for name in ("instance", "box", "results", "tmp")] + [control]:
    for folder, _, names in os.walk(root):
        for name in names:
            path = os.path.join(folder, name)
            if os.path.isfile(path) and not os.path.islink(path) and key in open(path, "rb").read():
                found += 1
                print("holds the key:", path)
print(f"key scan: {found} files hold the key")
sys.exit(found > 0)
PY
}

stop() {
	local status=0
	if [[ -f $run/mode && $(<"$run/mode") == live && -f $HOME/.cache/omp-run/key.env ]]; then scan_for_key || status=1; fi
	PATH="$run/bin:/usr/bin:/bin" "${control[@]}" stop "${name[@]}"
	if [[ -f $run/box/provider.pid ]]; then
		kill -- "-$(<"$run/box/provider.pid")" 2>/dev/null || true
		rm -- "$run/box/provider.pid"
	fi
	rm -f -- "$run/mode"
	return "$status"
}

case ${1-} in
setup) setup ;;
start) start "${2-}" ;;
stop) stop ;;
*) echo "usage: instance.sh setup | start rehearsal|live | stop" >&2; exit 2 ;;
esac

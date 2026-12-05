#!/usr/bin/env bash
set -euo pipefail

src=$(cd "$(dirname "$0")" && pwd)
root=$(mktemp -d "${TMPDIR:-$HOME/.cache/tmp}/omp-capture-test.XXXXXX")
trap 'rm -rf "$root"' EXIT
export TMPDIR="$root/tmp"
mkdir -p "$TMPDIR" "$root/bin"
fixtures="$root/backend/internal/agentctl/server/adapter/transport/acp/testdata/omp"
mkdir -p "$fixtures"
cp -r "$src" "$fixtures/capture"
cp "$src/../bash-complete.steps.json" "$fixtures/"
touch "$root/key.env"
export PATH="$root/bin:$PATH" EXPORT_LOG="$root/docker.log"

cat >"$root/bin/omp" <<'EOF'
#!/bin/bash
echo omp/19.0.0
EOF
cat >"$root/bin/go" <<'EOF'
#!/bin/bash
exit 0
EOF
cat >"$root/bin/docker" <<'EOF'
#!/bin/bash
printf '%s\n' "$*" >>"$EXPORT_LOG"
case "$1" in
  build) ;;
  create) echo test-container ;;
  start) exit "${START_STATUS:-0}" ;;
  cp)
    [[ $2 == test-container:/out/bash-complete.jsonl ]] || exit 99
    if [[ ${EXPORT_STATUS:-0} != 0 ]]; then
      printf 'partial export\n' >"$3"
      exit "$EXPORT_STATUS"
    fi
    printf 'new capture\n' >"$3"
    ;;
  rm) [[ $* == 'rm --force test-container' ]] ;;
  *) exit 99 ;;
esac
EOF
chmod +x "$root/bin/"{docker,omp,go}

run() {
  : >"$EXPORT_LOG"
  status=0
  msg=$(EXPORT_STATUS="$1" START_STATUS="$2" bash "$fixtures/capture/run-capture.sh" bash-complete "$root/key.env" 2>&1) || status=$?
  [[ $(grep -c '^rm --force test-container$' "$EXPORT_LOG") == 1 ]]
}

fail() { printf '%s\n%s\n' "$1" "$msg" >&2; exit 1; }
artifact="$fixtures/bash-complete.jsonl.unreviewed"
printf 'previous capture\n' >"$artifact"
run 17 0
[[ $status == 17 && $msg != *recorded* && $(cat "$artifact") == 'previous capture' ]] || fail 'failed export replaced or reported the previous capture'
rm "$artifact"
run 17 14
[[ $status == 17 && $msg != *recorded* && ! -e $artifact ]] || fail 'failed export published a partial artifact'
run 0 0
[[ $status == 0 && $msg == *recorded* && $(cat "$artifact") == 'new capture' ]] || fail 'successful export failed to publish the artifact'
run 0 14
[[ $status == 14 && $msg == *recorded* && $(cat "$artifact") == 'new capture' ]] || fail 'successful export hid the failed capture status'

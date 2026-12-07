#!/usr/bin/env bash
set -euo pipefail

src=$(cd "$(dirname "$0")" && pwd)
scratch=$(cd -P -- "$HOME/.cache/tmp" && pwd)
source_device=$(findmnt -rn -o SOURCE --target "$scratch")
[[ $source_device =~ ^/dev/sdd[0-9]*(\[.*\])?$ ]] || { echo "test scratch is not on /dev/sdd" >&2; exit 1; }
root=$(mktemp -d "$scratch/omp-capture-test.XXXXXX")
trap 'rm -rf "$root"' EXIT
export TMPDIR=/dev/shm/omp-capture-test-do-not-create
out="$root/raw"
mkdir -p "$out" "$root/bin"
fixtures="$root/checkout/apps/backend/internal/agentctl/server/adapter/transport/acp/testdata/omp"
mkdir -p "$fixtures"
cp -r "$src" "$fixtures/capture"
cp "$src/../bash-complete.steps.json" "$fixtures/"
touch "$root/key.env"
export PATH="$root/bin:$PATH" EXPORT_LOG="$root/docker.log" CAPTURE_TEST_ROOT="$root"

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
  build)
    overlay="${@: -1}/overlay.yml"
    if grep -q '"round19_overlay": "second"' "$overlay"; then
      image=sha256:second
    else
      image=sha256:first
    fi
    printf '%s\n' "$image" >"$CAPTURE_TEST_ROOT/tag"
    if [[ ${INTERLEAVE_FIXTURE:-} && $image == sha256:first ]]; then
      # The second invocation replaces the tag before the first can create.
      INTERLEAVE_FIXTURE= bash "$INTERLEAVE_FIXTURE" eval-failed "$CAPTURE_TEST_ROOT/key.env" "$CAPTURE_TEST_ROOT/raw" \
        >"$CAPTURE_TEST_ROOT/second.log" 2>&1 || exit $?
    fi
    echo "$image"
    ;;
  create)
    for arg; do
      case "$arg" in
        KANDEV_CAPTURE_STEPS=*eval-failed.steps.json) expected=sha256:second ;;
        KANDEV_CAPTURE_STEPS=*bash-complete.steps.json) expected=sha256:first ;;
        sha256:*) selected=$arg ;;
        kandev-omp-capture:local) selected=$(cat "$CAPTURE_TEST_ROOT/tag") ;;
      esac
    done
    if [[ $selected != "$expected" ]]; then
      echo "selected $selected for fixture built as $expected" >&2
      exit 98
    fi
    if [[ $expected == sha256:second ]]; then
      echo second-container
    else
      echo test-container
    fi
    ;;
  start) exit "${START_STATUS:-0}" ;;
  cp)
    [[ $2 == test-container:/out/bash-complete.jsonl || $2 == second-container:/out/eval-failed.jsonl ]] || exit 99
    if [[ ${EXPORT_STATUS:-0} != 0 ]]; then
      printf 'partial export\n' >"$3"
      exit "$EXPORT_STATUS"
    fi
    printf 'new capture\n' >"$3"
    ;;
  rm) [[ $* == 'rm --force test-container' || $* == 'rm --force second-container' ]] ;;
  *) exit 99 ;;
esac
EOF
chmod +x "$root/bin/"{docker,omp,go}

run() {
  : >"$EXPORT_LOG"
  status=0
  msg=$(EXPORT_STATUS="$1" START_STATUS="$2" bash "$fixtures/capture/run-capture.sh" bash-complete "$root/key.env" "$out" 2>&1) || status=$?
  [[ $(grep -c '^rm --force test-container$' "$EXPORT_LOG") == 1 ]]
  [[ ! -e "$fixtures/bash-complete.jsonl.unreviewed" ]] || fail 'unreviewed output reached the checkout'
  if compgen -G "$out/.omp-capture-*" >/dev/null; then fail 'left capture staging files behind'; fi
}

fail() { printf '%s\n%s\n' "$1" "$msg" >&2; exit 1; }
artifact="$out/bash-complete.jsonl.unreviewed"
status=0
: >"$EXPORT_LOG"
msg=$(bash "$fixtures/capture/run-capture.sh" bash-complete "$root/key.env" /dev/shm 2>&1) || status=$?
[[ $status != 0 && $msg == *'/dev/sdd'* && ! -s $EXPORT_LOG ]] || fail 'off-cache destination did not fail before Docker'
status=0
msg=$(bash "$fixtures/capture/run-capture.sh" bash-complete "$root/key.env" "$fixtures" 2>&1) || status=$?
[[ $status != 0 && $msg == *'outside the checkout'* && ! -s $EXPORT_LOG ]] || fail 'cache-backed checkout accepted raw output'

status=0
msg=$(bash "$fixtures/capture/run-capture.sh" ../bash-complete "$root/key.env" "$out" 2>&1) || status=$?
[[ $status != 0 && ! -s $EXPORT_LOG ]] || fail 'path traversal in the fixture name reached Docker'
printf 'previous capture\n' >"$artifact"
run 17 0
[[ $status == 17 && $msg != *recorded* && $(cat "$artifact") == 'previous capture' ]] || fail 'failed export replaced or reported the previous capture'
rm "$artifact"
run 17 14
[[ $status == 17 && $msg != *recorded* && ! -e $artifact ]] || fail 'failed export published a partial artifact'
mkdir "$artifact"
run 0 0
[[ $status != 0 && $msg != *recorded* && -d $artifact ]] || fail 'rename failure was reported as published'
rmdir "$artifact"
printf 'previous capture\n' >"$artifact"
exec {previous}<"$artifact"
run 0 0
[[ $status == 0 && $msg == *recorded* && $(cat "$artifact") == 'new capture' ]] || fail 'successful export failed to publish the artifact'
[[ $(cat <&"$previous") == 'previous capture' ]] || fail 'publication overwrote the prior open file instead of replacing it'
exec {previous}<&-
[[ $(stat -c %a "$artifact") == 600 ]] || fail 'raw artifact is not private'
run 0 14
[[ $status == 14 && $msg == *recorded* && $(cat "$artifact") == 'new capture' ]] || fail 'successful export hid the failed capture status'

printf '%s\n' '{"settings":{"omp_config":{"round19_overlay":"second"}}}' >"$fixtures/eval-failed.steps.json"
: >"$EXPORT_LOG"
status=0
msg=$(INTERLEAVE_FIXTURE="$fixtures/capture/run-capture.sh" bash "$fixtures/capture/run-capture.sh" bash-complete "$root/key.env" "$out" 2>&1) || status=$?
[[ $status == 0 && $msg == *recorded* ]] || fail 'concurrent build changed the first fixture image'
[[ $(cat "$out/eval-failed.jsonl.unreviewed") == 'new capture' ]]
[[ ! -e "$fixtures/eval-failed.jsonl.unreviewed" ]]
[[ $(grep -c '^rm --force .*container$' "$EXPORT_LOG") == 2 ]]

#!/usr/bin/env bash
set -euo pipefail

src=$(cd "$(dirname "$0")" && pwd)
scratch=$(cd -P -- "$HOME/.cache/tmp" && pwd)
cache_uuid=bdea9e5b-2aad-465b-bc28-9341cd97c078
scratch_uuid=$(findmnt -rn -o UUID --target "$scratch")
[[ $scratch_uuid == "$cache_uuid" ]] || { echo "test scratch is not on clem-cache ($cache_uuid)" >&2; exit 1; }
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
export REAL_PYTHON=$(command -v python3) REAL_FINDMNT=$(command -v findmnt)
export PATH="$root/bin:$PATH" EXPORT_LOG="$root/docker.log" CAPTURE_TEST_ROOT="$root"
export OMP_CAPTURE_DOCKER_ROOT="$root/daemon"
mkdir -p "$OMP_CAPTURE_DOCKER_ROOT"/{data,exec,tmp}
python3 -c 'import socket, sys; socket.socket(socket.AF_UNIX).bind(sys.argv[1])' "$OMP_CAPTURE_DOCKER_ROOT/docker.sock"
export DOCKER_HOST=tcp://must-not-use:2375 DOCKER_CONTEXT=shared BUILDX_BUILDER=foreign BUILDKIT_HOST=tcp://foreign
export FIRST_IMAGE=sha256:$(printf '%064x' 1) SECOND_IMAGE=sha256:$(printf '%064x' 2)
msg=$("$REAL_PYTHON" "$src/verify-daemon-storage.py" peer "$OMP_CAPTURE_DOCKER_ROOT" 2>&1) &&
  { echo 'a socket without a verifiable peer was accepted' >&2; exit 1; }
[[ $msg == *'cannot verify daemon storage'* ]]

cat >"$root/bin/python3" <<'EOF'
#!/bin/bash
# Docker itself is stubbed; there is no Engine peer for the positive cases.
if [[ $1 == */verify-daemon-storage.py && $2 == peer ]]; then
  exit 0
fi
exec "$REAL_PYTHON" "$@"
EOF
cat >"$root/bin/findmnt" <<'EOF'
#!/bin/bash
if [[ ${NESTED_MOUNT:-} && $* == '--list --json --output TARGET' ]]; then
  printf '{"filesystems":[{"target":"%s/data/buildkit/nested"}]}\n' "$OMP_CAPTURE_DOCKER_ROOT"
  exit 0
fi
exec "$REAL_FINDMNT" "$@"
EOF
chmod +x "$root/bin/"{findmnt,python3}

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
[[ $1 == --config && $2 == "$CAPTURE_TEST_ROOT/raw/".omp-capture-*/docker &&
   $3 == --host && $4 == "unix://$OMP_CAPTURE_DOCKER_ROOT/docker.sock" &&
   ${DOCKER_CONFIG:-} == "$2" && ${BUILDX_CONFIG:-} == "$2/buildx" &&
   ! ${DOCKER_HOST:-}${DOCKER_CONTEXT:-}${BUILDX_BUILDER:-}${BUILDKIT_HOST:-} ]] || exit 96
shift 4
if [[ $1 == buildx && $2 == build ]]; then
  [[ $3 == --builder && $4 == default && $5 == --load && $6 == --quiet && $7 == --iidfile ]] || exit 95
  shift
fi
printf '%s\n' "$*" >>"$EXPORT_LOG"
case "$1" in
  info)
    printf '{"DockerRootDir":"%s","Driver":"%s","Labels":["%s"]}\n' \
      "${SERVER_DATA_ROOT:-$OMP_CAPTURE_DOCKER_ROOT/data}" "${SERVER_DRIVER:-overlay2}" \
      "${SERVER_LABEL:-com.kandev.omp-capture=isolated-overlay2-v1}"
    ;;
  buildx)
    [[ $* == 'buildx inspect default' ]] || exit 94
    printf 'Driver: %s\nEndpoint: %s\n' "${BUILDER_DRIVER:-docker}" "${BUILDER_ENDPOINT:-default}"
    ;;
  image)
    [[ $2 == inspect && ( $5 == "$FIRST_IMAGE" || $5 == "$SECOND_IMAGE" ) ]] || exit 93
    echo "$5"
    ;;
  build)
    overlay="${@: -1}/overlay.yml"
    if grep -q '"round19_overlay": "second"' "$overlay"; then
      image=$SECOND_IMAGE
    else
      image=$FIRST_IMAGE
    fi
    printf '%s\n' "$image" >"$CAPTURE_TEST_ROOT/tag"
    if [[ ${INTERLEAVE_FIXTURE:-} && $image == "$FIRST_IMAGE" ]]; then
      # The second invocation replaces the tag before the first can create.
      INTERLEAVE_FIXTURE= bash "$INTERLEAVE_FIXTURE" eval-failed "$CAPTURE_TEST_ROOT/key.env" "$CAPTURE_TEST_ROOT/raw" \
        >"$CAPTURE_TEST_ROOT/second.log" 2>&1 || exit $?
    fi
    printf '%s\n' "$image" >"$7"
    ;;
  create)
    for arg; do
      case "$arg" in
        KANDEV_CAPTURE_STEPS=*eval-failed.steps.json) expected=$SECOND_IMAGE ;;
        KANDEV_CAPTURE_STEPS=*bash-complete.steps.json) expected=$FIRST_IMAGE ;;
        sha256:*) selected=$arg ;;
        kandev-omp-capture:local) selected=$(cat "$CAPTURE_TEST_ROOT/tag") ;;
      esac
    done
    if [[ $selected != "$expected" ]]; then
      echo "selected $selected for fixture built as $expected" >&2
      exit 98
    fi
    if [[ $expected == "$SECOND_IMAGE" ]]; then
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

findmnt() {
  if [[ $# == 5 && $1 == -rn && $2 == -o && $4 == --target ]]; then
    case "$3" in
      SOURCE) if [[ -n ${CAPTURE_TEST_SOURCE:-} ]]; then printf '%s\n' "$CAPTURE_TEST_SOURCE"; return; fi ;;
      UUID) if [[ $5 == "${CAPTURE_TEST_BAD_PATH:-}" ]]; then printf '%s\n' "$CAPTURE_TEST_BAD_UUID"; return; fi ;;
    esac
  fi
  command findmnt "$@"
}
mktemp() {
  if [[ -n ${CAPTURE_TEST_BAD_PATH:-} ]]; then printf 'mktemp\n' >>"$EXPORT_LOG"; fi
  command mktemp "$@"
}
export -f findmnt mktemp

ln -s "$out" "$root/output-link"
printf 'previous capture\n' >"$artifact"
for path in "$out" "$OMP_CAPTURE_DOCKER_ROOT/data"; do
  for uuid in 00000000-0000-0000-0000-000000000001 ''; do
    : >"$EXPORT_LOG"
    status=0
    msg=$(CAPTURE_TEST_SOURCE=/dev/sdd CAPTURE_TEST_BAD_PATH="$path" CAPTURE_TEST_BAD_UUID="$uuid" \
      bash "$fixtures/capture/run-capture.sh" bash-complete "$root/key.env" "$root/output-link" 2>&1) || status=$?
    [[ $status == 2 && $msg == *"$cache_uuid"* && $msg == *"$path"* && ! -s $EXPORT_LOG &&
      $(cat "$artifact") == 'previous capture' ]] || fail 'wrong or blank filesystem UUID did not fail before mutation'
  done
done
CAPTURE_TEST_SOURCE=/dev/sdz run 0 0
[[ $status == 0 && $msg == *recorded* && $(cat "$artifact") == 'new capture' ]] ||
  fail 'renumbered device with the capture filesystem UUID was rejected'
rm "$artifact"

status=0
: >"$EXPORT_LOG"
msg=$(bash "$fixtures/capture/run-capture.sh" bash-complete "$root/key.env" /dev/shm 2>&1) || status=$?
[[ $status != 0 && $msg == *"$cache_uuid"* && ! -s $EXPORT_LOG ]] || fail 'off-cache destination did not fail before Docker'
status=0
msg=$(bash "$fixtures/capture/run-capture.sh" bash-complete "$root/key.env" "$fixtures" 2>&1) || status=$?
[[ $status != 0 && $msg == *'outside the checkout'* && ! -s $EXPORT_LOG ]] || fail 'cache-backed checkout accepted raw output'

status=0
msg=$(bash "$fixtures/capture/run-capture.sh" ../bash-complete "$root/key.env" "$out" 2>&1) || status=$?
[[ $status != 0 && ! -s $EXPORT_LOG ]] || fail 'path traversal in the fixture name reached Docker'
status=0
msg=$(env -u OMP_CAPTURE_DOCKER_ROOT bash "$fixtures/capture/run-capture.sh" bash-complete "$root/key.env" "$out" 2>&1) || status=$?
[[ $status != 0 && ! -s $EXPORT_LOG ]] || fail 'implicit default daemon was allowed'
for invalid in SERVER_DATA_ROOT=/var/lib/docker SERVER_DRIVER=overlayfs SERVER_LABEL=shared \
    BUILDER_DRIVER=docker-container BUILDER_ENDPOINT=shared; do
  : >"$EXPORT_LOG"
  status=0
  msg=$(env "$invalid" bash "$fixtures/capture/run-capture.sh" bash-complete "$root/key.env" "$out" 2>&1) || status=$?
  [[ $status != 0 && $msg == *'capture Docker:'* ]] || fail "unverified storage or builder allowed: $invalid"
  if grep -Eq '^(build |create |start |cp |rm )' "$EXPORT_LOG"; then fail "unverified endpoint was mutated: $invalid"; fi
done
: >"$EXPORT_LOG"
ln -s /dev/shm "$OMP_CAPTURE_DOCKER_ROOT/data/overlay2"
status=0
msg=$(bash "$fixtures/capture/run-capture.sh" bash-complete "$root/key.env" "$out" 2>&1) || status=$?
[[ $status != 0 && $msg == *'capture Docker:'* && $msg == *"$OMP_CAPTURE_DOCKER_ROOT/data/overlay2"* &&
  ! -s $EXPORT_LOG ]] || fail 'unverified snapshot storage reached Docker'
rm "$OMP_CAPTURE_DOCKER_ROOT/data/overlay2"
mkdir -p "$OMP_CAPTURE_DOCKER_ROOT/data/buildkit"
ln -s /dev/shm "$OMP_CAPTURE_DOCKER_ROOT/data/buildkit/cache.db"
status=0
msg=$(bash "$fixtures/capture/run-capture.sh" bash-complete "$root/key.env" "$out" 2>&1) || status=$?
[[ $status != 0 && $msg == *'capture Docker:'* && ! -s $EXPORT_LOG ]] ||
  fail 'nested off-cache BuildKit database reached Docker'
rm "$OMP_CAPTURE_DOCKER_ROOT/data/buildkit/cache.db"
for storage in exec tmp data/containerd/daemon; do
  mkdir -p "$OMP_CAPTURE_DOCKER_ROOT/$storage"
  ln -s /dev/shm "$OMP_CAPTURE_DOCKER_ROOT/$storage/escape"
  status=0
  msg=$(bash "$fixtures/capture/run-capture.sh" bash-complete "$root/key.env" "$out" 2>&1) || status=$?
  [[ $status != 0 && $msg == *'capture Docker:'* && ! -s $EXPORT_LOG ]] ||
    fail "nested off-cache $storage path reached Docker"
  rm "$OMP_CAPTURE_DOCKER_ROOT/$storage/escape"
done
mkdir -p "$OMP_CAPTURE_DOCKER_ROOT/data/buildkit/nested"
status=0
msg=$(NESTED_MOUNT=1 bash "$fixtures/capture/run-capture.sh" bash-complete "$root/key.env" "$out" 2>&1) || status=$?
[[ $status != 0 && $msg == *'nested mount'* && ! -s $EXPORT_LOG ]] ||
  fail 'nested BuildKit mount reached Docker'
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

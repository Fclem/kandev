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
cp "$src"/../{bash-complete,eval-failed}.steps.json "$fixtures/"
export FAKE_KEY=not-a-real-key-0123456789
printf 'ANTHROPIC_API_KEY=%s\n' "$FAKE_KEY" >"$root/key.env"
chmod 600 "$root/key.env"
export REAL_PYTHON=$(command -v python3) REAL_FINDMNT=$(command -v findmnt)
export PATH="$root/bin:$PATH" EXPORT_LOG="$root/docker.log" CAPTURE_TEST_ROOT="$root"
export OMP_CAPTURE_DOCKER_ROOT="$root/daemon"
mkdir -p "$OMP_CAPTURE_DOCKER_ROOT"/{data,exec,tmp}
python3 -c 'import socket, sys; socket.socket(socket.AF_UNIX).bind(sys.argv[1])' "$OMP_CAPTURE_DOCKER_ROOT/docker.sock"
export DOCKER_HOST=tcp://must-not-use:2375 DOCKER_CONTEXT=shared BUILDX_BUILDER=foreign BUILDKIT_HOST=tcp://foreign
export STUB_IMAGE=sha256:$(printf '%064x' 1) SECOND_IMAGE=sha256:$(printf '%064x' 2)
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
if [[ ${NESTED_MOUNT:-} && $* == '--list --json --output TARGET,FSTYPE' ]]; then
  printf '{"filesystems":[{"target":"%s/data/buildkit/nested","fstype":"ext4"}]}\n' "$OMP_CAPTURE_DOCKER_ROOT"
  exit 0
fi
exec "$REAL_FINDMNT" "$@"
EOF
chmod +x "$root/bin/"{findmnt,python3}

cat >"$root/bin/omp" <<'EOF'
#!/bin/bash
echo omp/19.8.11
EOF
cat >"$root/bin/go" <<'EOF'
#!/bin/bash
while [[ $1 != -o ]]; do shift; done
printf '#!/bin/bash\n' >"$2"
chmod +x "$2"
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
    [[ $2 == inspect && ( $5 == "$STUB_IMAGE" || $5 == "$SECOND_IMAGE" ) ]] || exit 93
    echo "$5"
    ;;
  build)
    [[ $("${@: -1}/bin/omp" --version) == omp/19.8.11 && -f ${@: -1}/steps/bash-complete.steps.json ]] || exit 92
    printf '%s\n' "$STUB_IMAGE" >"$CAPTURE_TEST_ROOT/tag"
    if [[ ${INTERLEAVE_FIXTURE:-} ]]; then
      # The second invocation replaces the tag before the first can create.
      INTERLEAVE_FIXTURE= STUB_IMAGE=$SECOND_IMAGE bash "$INTERLEAVE_FIXTURE" eval-failed "$CAPTURE_TEST_ROOT/key.env" "$CAPTURE_TEST_ROOT/raw" \
        >"$CAPTURE_TEST_ROOT/second.log" 2>&1 || exit $?
    fi
    printf '%s\n' "$STUB_IMAGE" >"$7"
    ;;
  create)
    [[ " $* " == *" $STUB_IMAGE bash /opt/capture/capture-case.sh "* ]] || { echo "wrong image: $*" >&2; exit 98; }
    if [[ ${@: -1} == rehearse ]]; then
      [[ $* == 'create --network none '* && $* != *--env* ]] || exit 97
      echo rehearsal-container
    else
      [[ $* == "create --env-file $CAPTURE_TEST_ROOT/key.env "* ]] || exit 97
      echo "${@: -1}-container"
    fi
    ;;
  start)
    [[ $3 != rehearsal-container ]] || exit "${REHEARSAL_STATUS:-0}"
    exit "${START_STATUS:-0}"
    ;;
  cp)
    [[ $2 == bash-complete-container:/out/bash-complete.jsonl || $2 == eval-failed-container:/out/eval-failed.jsonl ]] || exit 99
    if [[ ${EXPORT_STATUS:-0} != 0 ]]; then
      printf 'partial export\n' >"$3"
      exit "$EXPORT_STATUS"
    fi
    printf 'new capture%s\n' "${LEAK:-}" >"$3"
    ;;
  rm) [[ $* == 'rm --force '*-container ]] ;;
  *) exit 99 ;;
esac
EOF
chmod +x "$root/bin/"{docker,omp,go}

run() {
  : >"$EXPORT_LOG"
  status=0
  msg=$(EXPORT_STATUS="$1" START_STATUS="$2" bash "$fixtures/capture/run-capture.sh" bash-complete "$root/key.env" "$out" 2>&1) || status=$?
  [[ $(grep -c '^rm --force rehearsal-container$' "$EXPORT_LOG") == 1 ]] || fail 'left a rehearsal container behind'
  [[ $(grep -c '^rm --force bash-complete-container$' "$EXPORT_LOG") == 1 ]] || fail 'left a capture container behind'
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
[[ $status == 17 && $msg != *recorded* && ! -e $artifact && ! -e $out/bash-complete.jsonl.failed ]] || fail 'failed export published a partial artifact'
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
printf 'previous capture\n' >"$artifact"
run 0 14
[[ $status == 14 && $msg != *recorded* && $(cat "$artifact") == 'previous capture' &&
  $(cat "$out/bash-complete.jsonl.failed") == 'new capture' ]] || fail 'a failed capture was published as a recording'
rm "$artifact" "$out/bash-complete.jsonl.failed"

capture() {
  : >"$EXPORT_LOG"
  status=0
  msg=$(env "${stub[@]}" bash "$fixtures/capture/run-capture.sh" "$@" 2>&1) || status=$?
  [[ $msg != *"$FAKE_KEY"* ]] || fail 'the key was printed'
}
no_live_container() { ! grep -q '^create --env-file' "$EXPORT_LOG"; }

stub=(REHEARSAL_STATUS=1)
capture all "$root/key.env" "$out"
[[ $status == 1 && $msg == *'rehearsal failed: bash-complete'* ]] && no_live_container || fail 'a failed rehearsal reached the provider'
stub=(START_STATUS=0)
sed -i 's/19\.8\.11/19.8.12/' "$root/bin/omp"
capture all "$root/key.env" "$out"
[[ $status == 2 && $msg == *'requires omp/19.8.11, found omp/19.8.12'* ]] && ! grep -q '^\(build\|create\) ' "$EXPORT_LOG" ||
  fail 'another OMP version was accepted'
sed -i 's/19\.8\.12/19.8.11/' "$root/bin/omp"
capture all rehearse "$out"
[[ $status == 0 && $(grep -c '^create --network none' "$EXPORT_LOG") == 2 ]] && no_live_container || fail 'rehearsal needs no key'
[[ -z $(ls -A "$out") ]] || fail 'a rehearsal left files behind'

touch "$out/bash-complete.jsonl.unreviewed"
capture all "$root/key.env" "$out"
[[ $status == 0 && $msg == *'skipped bash-complete'* && $(grep -c '^create --env-file' "$EXPORT_LOG") == 1 &&
  -s $out/eval-failed.jsonl.unreviewed ]] || fail 'all did not capture exactly the missing fixture'
rm "$out"/*.unreviewed
stub=(START_STATUS=14)
capture all "$root/key.env" "$out"
[[ $status == 14 && $(grep -c '^create --env-file' "$EXPORT_LOG") == 1 ]] || fail 'the run continued after a failed capture'
rm "$out"/*.failed
stub=("LEAK=$FAKE_KEY")
capture bash-complete "$root/key.env" "$out"
[[ $status != 0 && $msg == *'contains the provider key'* && -z $(ls -A "$out") ]] || fail 'an export with the key was published'

stub=(START_STATUS=0)
bad_key() {
  capture bash-complete "$root/bad.env" "$out"
  [[ $status != 0 && $msg == *'key file'* && ! -s $EXPORT_LOG ]] || fail "accepted a key file with $1"
}
printf 'ANTHROPIC_API_KEY=%s\n' "$FAKE_KEY" >"$root/bad.env"
chmod 640 "$root/bad.env"
bad_key 'group access'
chmod 600 "$root/bad.env"
for line in "ANTHROPIC_API_KEY=\"$FAKE_KEY\"" "export ANTHROPIC_API_KEY=$FAKE_KEY" "OPENAI_API_KEY=$FAKE_KEY" \
    'ANTHROPIC_API_KEY=' "ANTHROPIC_API_KEY=$FAKE_KEY"$'\nOTHER=1'; do
  printf '%s\n' "$line" >"$root/bad.env"
  bad_key 'a malformed line'
done

: >"$EXPORT_LOG"
status=0
msg=$(INTERLEAVE_FIXTURE="$fixtures/capture/run-capture.sh" bash "$fixtures/capture/run-capture.sh" bash-complete "$root/key.env" "$out" 2>&1) || status=$?
[[ $status == 0 && $msg == *recorded* ]] || fail 'concurrent build changed the first fixture image'
[[ $(cat "$out/eval-failed.jsonl.unreviewed") == 'new capture' ]]
[[ ! -e "$fixtures/eval-failed.jsonl.unreviewed" ]]
[[ $(grep -c '^rm --force .*container$' "$EXPORT_LOG") == 4 ]]
echo 'run-capture tests passed'

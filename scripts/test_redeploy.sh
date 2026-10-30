#!/usr/bin/env bash
# Tests for scripts/redeploy-full.sh. Run: bash scripts/test_redeploy.sh
#
# Sources the real script (its main() does not run when sourced) and
# replaces only poll_job — the one function that talks to the node during
# the wait — with a scripted sequence. wait_for_job, api_listen and
# operator_probe run unmodified; operator_probe talks to a real local TLS
# server so the pin-mismatch branch is exercised by real curl.
set -uo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=redeploy-full.sh
source "$HERE/redeploy-full.sh"
set +e  # the sourced script turned on -e; assertions handle failures here

TMP=$(mktemp -d)
trap 'rm -rf "$TMP"; [ -n "${SRV_PID:-}" ] && kill "$SRV_PID" 2>/dev/null' EXIT
PASS=0; FAILS=0
pass() { PASS=$((PASS + 1)); printf '  ok   %s\n' "$1"; }
bad()  { FAILS=$((FAILS + 1)); printf '  FAIL %s\n' "$1"; }

HOST=testnode; REMOTE_USER=tester; UNIT=leap-install-test
JOB_DIR=/var/lib/leap/install; NODE_LOG=$JOB_DIR/install-test.log
POLL_DELAY=0

# ---------------------------------------------------------------------------
echo "wait_for_job"

# Responses, one per poll, separated by lines of '%%'. A response of
# SSHFAIL makes poll_job fail like a dropped SSH connection.
script_polls() { printf '%s' "$1" > "$TMP/polls"; echo 0 > "$TMP/n"; }
poll_job() {
  local n
  n=$(cat "$TMP/n"); echo $((n + 1)) > "$TMP/n"
  local r
  r=$(awk -v want="$n" 'BEGIN{RS="%%\n"} NR==want+1 {printf "%s", $0}' "$TMP/polls")
  [ "$r" = "SSHFAIL" ] && return 255
  [ -z "$r" ] && return 255   # ran off the end
  printf '%s' "$r"
}

run_wait() {  # → prints JOB_EXIT=..., exit status of the subshell
  ( LOCAL_LOG="$TMP/local.log"; wait_for_job >"$TMP/out" 2>&1; echo "JOB_EXIT=$JOB_EXIT" >>"$TMP/out" )
}

script_polls 'MARK active
[install] step 1
%%
SSHFAIL%%
SSHFAIL%%
SSHFAIL%%
MARK active
[install] step 1
[install] restarting mihomo
%%
MARK inactive
[install] step 1
[install] DONE
INSTALL_EXIT=0
'
if run_wait && grep -q '^JOB_EXIT=0$' "$TMP/out" && grep -q 'INSTALL_EXIT=0' "$TMP/local.log" \
   && [ "$(grep -c 'SSH to testnode unavailable' "$TMP/out")" = 3 ]; then
  pass "rides out 3 dropped SSH polls mid-install, reports exit 0, saves the log"
else bad "dropped polls then success"; cat "$TMP/out"; fi

script_polls 'MARK active
%%
MARK inactive
boom
INSTALL_EXIT=7
'
if run_wait && grep -q '^JOB_EXIT=7$' "$TMP/out"; then
  pass "reports a non-zero install exit"
else bad "non-zero exit"; cat "$TMP/out"; fi

# The marker wins even if the unit is already collected (inactive).
script_polls 'MARK inactive
INSTALL_EXIT=0
'
if run_wait && grep -q '^JOB_EXIT=0$' "$TMP/out"; then
  pass "a fast job already collected still counts (marker first)"
else bad "fast job"; cat "$TMP/out"; fi

script_polls 'MARK active
partial
%%
MARK inactive
partial
'
if ! run_wait && grep -q 'ended without INSTALL_EXIT' "$TMP/out"; then
  pass "a unit that dies without the marker fails, not hangs"
else bad "died without marker"; cat "$TMP/out"; fi

# Unit never seen active: only give up after a few polls (it may not be
# visible yet on the first).
script_polls 'MARK inactive
%%
MARK inactive
%%
MARK inactive
'
if ! run_wait && grep -q 'ended without INSTALL_EXIT' "$TMP/out" && [ "$(cat "$TMP/n")" = 3 ]; then
  pass "a unit that never ran fails after 3 polls"
else bad "never ran"; cat "$TMP/out"; fi

script_polls 'SSHFAIL%%'
if ! ( INSTALL_DEADLINE=0; LOCAL_LOG="$TMP/local.log"; wait_for_job >"$TMP/out" 2>&1 ) \
   && grep -q 'may still be running' "$TMP/out"; then
  pass "SSH never coming back hits the deadline with a 'may still be running' message"
else bad "deadline"; cat "$TMP/out"; fi

# ---------------------------------------------------------------------------
echo "api_listen"
check_listen() {  # yaml, want_host, want_port, want_listen, label
  printf '%s' "$1" > "$TMP/gw.yaml"
  PULLED_YAML="$TMP/gw.yaml"; api_listen
  if [ "$API_HOST" = "$2" ] && [ "$API_PORT" = "$3" ] && [ "$API_LISTEN" = "$4" ]; then pass "$5"
  else bad "$5 (got host=$API_HOST port=$API_PORT listen=$API_LISTEN)"; fi
}
check_listen 'api:
    listen: 0.0.0.0:18080
    token: ""
' 127.0.0.1 18080 0.0.0.0:18080 "0.0.0.0 → probe loopback on the node"
check_listen 'api:
  listen: "127.0.0.1:19000"   # comment
' 127.0.0.1 19000 127.0.0.1:19000 "quoted value with trailing comment"
check_listen 'dns:
  listen: 10.8.12.1:53
api:
  token: x
subscribe:
  listen: 9.9.9.9:1
' 127.0.0.1 18080 127.0.0.1:18080 "another section's listen: is ignored; default when api has none"
check_listen 'api:
  listen: 192.168.70.92:18080
node:
  x: 1
' 192.168.70.92 18080 192.168.70.92:18080 "specific bind address kept"

# ---------------------------------------------------------------------------
echo "operator_probe (real curl against a local TLS server)"
openssl ecparam -name prime256v1 -genkey -noout -out "$TMP/k.pem" 2>/dev/null
openssl req -new -x509 -key "$TMP/k.pem" -out "$TMP/c.pem" -days 1 -subj /CN=t 2>/dev/null
REAL_PIN="sha256//$(openssl x509 -in "$TMP/c.pem" -pubkey -noout | openssl pkey -pubin -outform der | openssl dgst -sha256 -binary | openssl enc -base64)"
PORT=$(python3 -c 'import socket; s=socket.socket(); s.bind(("127.0.0.1",0)); print(s.getsockname()[1]); s.close()')
openssl s_server -quiet -www -accept "$PORT" -cert "$TMP/c.pem" -key "$TMP/k.pem" >/dev/null 2>&1 &
SRV_PID=$!
for _ in 1 2 3 4 5 6 7 8 9 10; do nc -z 127.0.0.1 "$PORT" 2>/dev/null && break; sleep 0.2; done

HOST=127.0.0.1; API_PORT=$PORT; API_LISTEN="0.0.0.0:$PORT"
PIN=$REAL_PIN
if ( operator_probe >"$TMP/out" 2>&1 ) && grep -q 'reachable from this machine' "$TMP/out"; then
  pass "right pin → reachable"
else bad "right pin"; cat "$TMP/out"; fi

PIN="sha256//AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="
if ! ( operator_probe >"$TMP/out" 2>&1 ) && grep -q 'PIN MISMATCH' "$TMP/out"; then
  pass "wrong key on the operator's path → deploy fails"
else bad "pin mismatch must fail"; cat "$TMP/out"; fi

kill "$SRV_PID" 2>/dev/null; wait "$SRV_PID" 2>/dev/null; SRV_PID=""
PIN=$REAL_PIN
if ( operator_probe >"$TMP/out" 2>&1 ) && grep -q 'not reachable from this machine' "$TMP/out" \
   && grep -q 'FeiLian terminal' "$TMP/out"; then
  pass "unreachable (e.g. FeiLian terminal) → warning only, deploy continues"
else bad "unreachable must only warn"; cat "$TMP/out"; fi

API_LISTEN="127.0.0.1:$PORT"
if ( operator_probe >"$TMP/out" 2>&1 ) && grep -q 'loopback only' "$TMP/out"; then
  pass "loopback-only listen → probe skipped"
else bad "loopback skip"; cat "$TMP/out"; fi

# ---------------------------------------------------------------------------
echo
echo "$PASS passed, $FAILS failed"
[ "$FAILS" = 0 ]

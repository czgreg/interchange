#!/usr/bin/env bash
# scripts/redeploy-full.sh — yaml-first full reinstall to a node.
#
# Pulls /etc/leap/gateway.yaml from <host> as the staging input (so we
# never accidentally clobber the on-node config with a stale local one),
# stages a fresh tarball, ships it, runs install.sh, verifies version +
# services. Intended for full-stack reinstalls (new service files, new
# install.sh, schema migration). For pure binary swaps use `make deploy-92`
# / `scripts/deploy.sh` — they're faster and don't touch the unit files.
#
# Usage:
#   scripts/redeploy-full.sh <host>            # e.g. 192.0.2.10
#
# Env:
#   REMOTE_USER       SSH user (required; make passes it from NODE)
#   GOARCH            target arch (default amd64)
#   LEAP_TOKEN        API bearer token, if the node has one
#
# Why install.sh runs detached (2026-10-30): when the operator machine is a
# FeiLian terminal of the node it deploys to, its SSH session is carried by
# that node's own mihomo — and install.sh restarts mihomo. The session that
# was streaming install.sh died mid-install ("Connection closed by remote
# host"); install.sh itself finished, but every post-install check after it
# was skipped. Now install.sh runs in a transient systemd unit that outlives
# any SSH session, and this script polls its log over fresh connections.
#
# For the same reason the API is verified ON the node, over SSH to its
# loopback: a FeiLian terminal cannot reach the node's API port at all (the
# anti-terminal nft rule drops it, by design). Reachability from the
# operator machine is still probed, but only warns — except a pin mismatch,
# which fails: something on that path presents a different key.
#
# The script is sourceable (tests): nothing runs unless it is executed.

set -euo pipefail

log()  { printf '\033[1;34m[redeploy]\033[0m %s\n' "$*"; }
ok()   { printf '\033[1;32m[redeploy]\033[0m %s\n' "$*"; }
warn() { printf '\033[1;33m[redeploy][WARN]\033[0m %s\n' "$*" >&2; }
fail() { printf '\033[1;31m[redeploy][FAIL]\033[0m %s\n' "$*" >&2; exit 1; }

# Tunables (env-overridable so tests run fast).
POLL_DELAY="${REDEPLOY_POLL_DELAY:-3}"
INSTALL_DEADLINE="${REDEPLOY_INSTALL_DEADLINE:-900}"

# remote <command-string> — one fresh SSH connection per call. $SSH is
# intentionally word-split (it is "ssh -o ... user@host").
remote() { $SSH "$1"; }

# The job that runs install.sh on the node, as root, inside the transient
# unit. Writes INSTALL_EXIT=<code> as its last log line; wait_for_job keys
# on that marker, never on SSH staying up.
INSTALL_JOB='#!/bin/bash
LOG="$1"
{
  cd /tmp || exit 10
  rm -rf leap-stage
  tar --no-same-owner -xzf leap-stage.tgz 2>/dev/null
  if [ ! -f leap-stage/install.sh ]; then
    echo "[job] leap-stage.tgz did not extract an install.sh"
    echo INSTALL_EXIT=11
    exit 11
  fi
  cd leap-stage && bash install.sh
  rc=$?
  echo INSTALL_EXIT=$rc
} > "$LOG" 2>&1
'

# launch_detached <job-script> — ship the job script and start it in a
# transient systemd unit, then return at once. Uses globals UNIT, NODE_LOG.
#
# Exit codes from the remote side, mapped below:
#   3  another leap-install-* unit is already running on the node
#   4  systemd-run is missing
#   5  systemd-run refused to start the unit
#   255 SSH dropped — the unit may or may not have started; wait_for_job
#       finds out instead of guessing.
launch_detached() {
  local job="$1" rc=0
  # Job script and log go in a root-only directory, not /tmp: the paths
  # are predictable, root writes them, and the log carries mihomo's
  # connection lines (terminal IPs, domains).
  printf '%s' "$job" | remote "sudo -n bash -c 'install -d -m 0700 ${JOB_DIR} && umask 077 && cat > ${JOB_DIR}/${UNIT}.sh'" \
    || fail "could not write the install job to the node"
  remote "sudo -n bash -c '
    if systemctl list-units --type=service --state=active --no-legend \"leap-install-*\" | grep -q leap-install-; then exit 3; fi
    command -v systemd-run >/dev/null || exit 4
    systemd-run --quiet --collect --unit=${UNIT} --property=Type=exec /bin/bash ${JOB_DIR}/${UNIT}.sh ${NODE_LOG} || exit 5
  '" || rc=$?
  case "$rc" in
    0)   return 0 ;;
    3)   fail "another leap-install-* unit is already running on $HOST — wait for it, or: systemctl status 'leap-install-*'" ;;
    4)   fail "systemd-run not found on $HOST" ;;
    5)   fail "systemd-run refused to start $UNIT on $HOST" ;;
    255) warn "SSH dropped while starting $UNIT — checking whether it started anyway" ;;
    *)   fail "starting $UNIT on $HOST failed (exit $rc)" ;;
  esac
}

# poll_job — print "MARK <unit-state>" then the job's log so far. Exit
# status is SSH's: 255 means the connection failed (expected while mihomo
# restarts), and wait_for_job just tries again.
poll_job() {
  remote "sudo -n bash -c 'echo MARK \$(systemctl is-active ${UNIT} 2>/dev/null || true); cat ${NODE_LOG} 2>/dev/null || true'"
}

# wait_for_job — poll until the log carries INSTALL_EXIT=<n>, the unit is
# gone without one, or INSTALL_DEADLINE passes. Saves the log to
# LOCAL_LOG and sets JOB_EXIT. Fails (exits) on every outcome but success.
wait_for_job() {
  local start=$SECONDS out state body code ssh_fail=0 seen_active=0 polls=0
  JOB_EXIT=""
  while :; do
    polls=$((polls + 1))
    if out=$(poll_job 2>/dev/null); then
      ssh_fail=0
      state=$(printf '%s\n' "$out" | sed -n '1s/^MARK //p')
      body=$(printf '%s\n' "$out" | sed '1d')
      code=$(printf '%s\n' "$body" | sed -n 's/^INSTALL_EXIT=\([0-9][0-9]*\)$/\1/p' | tail -1)
      if [ -n "$code" ]; then
        printf '%s\n' "$body" > "$LOCAL_LOG"
        JOB_EXIT="$code"
        return 0
      fi
      if [ "$state" = "active" ] || [ "$state" = "activating" ]; then
        seen_active=1
        log "  install running ($(( SECONDS - start ))s, $(printf '%s\n' "$body" | wc -l | tr -d ' ') log lines)"
      elif [ "$seen_active" = 1 ] || [ "$polls" -ge 3 ]; then
        # The unit is gone and never wrote its marker: killed, or never ran.
        printf '%s\n' "$body" > "$LOCAL_LOG"
        printf '%s\n' "$body" | tail -20 >&2
        fail "install job $UNIT on $HOST ended without INSTALL_EXIT (state=${state:-unknown}) — node log: $NODE_LOG"
      fi
    else
      ssh_fail=$((ssh_fail + 1))
      log "  SSH to $HOST unavailable (expected while mihomo restarts) — retrying ($ssh_fail)"
    fi
    if [ $(( SECONDS - start )) -ge "$INSTALL_DEADLINE" ]; then
      fail "install on $HOST still unconfirmed after ${INSTALL_DEADLINE}s — it may still be running; check: systemctl status $UNIT; cat $NODE_LOG"
    fi
    sleep "$POLL_DELAY"
  done
}

# api_listen — set API_HOST/API_PORT from the pulled yaml's api.listen.
# Scoped to the api: block so another section's `listen:` cannot match.
api_listen() {
  local listen
  listen=$(sed -n '/^api:/,/^[^[:space:]#]/{s/^[[:space:]]*listen:[[:space:]]*"\{0,1\}\([^"#[:space:]]*\)"\{0,1\}.*/\1/p;}' "$PULLED_YAML" | head -1)
  [ -n "$listen" ] || listen="127.0.0.1:18080"   # config default
  API_LISTEN="$listen"
  API_PORT="${listen##*:}"
  API_HOST="${listen%:*}"
  case "$API_HOST" in
    ""|0.0.0.0|"[::]"|"::") API_HOST=127.0.0.1 ;;
  esac
}

# node_verify — check the API from the node itself, over SSH to loopback,
# pinned. Sets PIN, VER, SVC. The token rides SSH stdin into the remote
# shell's memory and on into curl's stdin (-H @-): it never lands on a
# command line (where `ps` would show it) or on disk.
node_verify() {
  local script out pinv curl_rc http body i
  read -r -d '' script <<'REMOTE' || true
TOK=$(cat)
PIN=$(/usr/local/bin/leap-gateway --config /etc/leap/gateway.yaml --print-tls-pin 2>/dev/null)
echo "PIN=$PIN"
[ -n "$PIN" ] || exit 0
B=$(mktemp)
trap "rm -f $B" EXIT
URL=https://__HOST__:__PORT__/api/proxies/active
if [ -n "$TOK" ]; then
  HTTP=$(printf "Authorization: Bearer %s\n" "$TOK" | curl -s -o $B -w "%{http_code}" --max-time 6 -k --pinnedpubkey "$PIN" -H @- $URL)
else
  HTTP=$(curl -s -o $B -w "%{http_code}" --max-time 6 -k --pinnedpubkey "$PIN" $URL)
fi
echo "CURL_EXIT=$?"
echo "HTTP=$HTTP"
echo "BODY=$(tr -d "\n" < $B)"
REMOTE
  script="${script//__HOST__/$API_HOST}"
  script="${script//__PORT__/$API_PORT}"

  PIN=""; VER=""; SVC=""
  for i in 1 2 3 4 5 6 7 8 9 10; do
    if out=$(printf '%s' "${LEAP_TOKEN:-}" | remote "sudo -n bash -c '$script'" 2>/dev/null); then
      pinv=$(printf '%s\n' "$out" | sed -n 's/^PIN=//p')
      curl_rc=$(printf '%s\n' "$out" | sed -n 's/^CURL_EXIT=//p')
      http=$(printf '%s\n' "$out" | sed -n 's/^HTTP=//p')
      body=$(printf '%s\n' "$out" | sed -n 's/^BODY=//p')
      [ -n "$pinv" ] && PIN="$pinv"
      if [ "$http" = "200" ]; then
        VER=$(printf '%s' "$body" | python3 -c "import sys,json; print(json.load(sys.stdin)['leap']['gateway_version'])" 2>/dev/null || echo UNKNOWN)
        SVC=$(printf '%s' "$body" | python3 -c "import sys,json; print(json.load(sys.stdin)['leap']['services'])" 2>/dev/null || echo UNKNOWN)
        return 0
      fi
      if [ "$http" = "401" ]; then
        fail "API on $HOST answered 401 — LEAP_TOKEN is missing or wrong (see local.mk)"
      fi
      log "  API not ready yet on $HOST (pin=${pinv:+yes}${pinv:-no} curl=${curl_rc:-?} http=${http:-?}) — retrying"
    else
      log "  SSH to $HOST unavailable — retrying"
    fi
    sleep "$POLL_DELAY"
  done
  [ -n "$PIN" ] || fail "no API cert pin from $HOST — check 'journalctl -u leap-gateway' for 'api tls'"
  fail "API on $HOST did not answer over pinned HTTPS on its loopback — check 'journalctl -u leap-gateway'"
}

# operator_probe — can THIS machine reach the API? Informational, except a
# pin mismatch. Uses /healthz (no token needed); any HTTP status counts as
# reachable.
operator_probe() {
  local rc=0 code
  case "$API_LISTEN" in
    127.0.0.1:*|localhost:*|"[::1]":*)
      log "API listens on loopback only — skipping the check from this machine"
      return 0 ;;
  esac
  code=$(curl -s -o /dev/null -w '%{http_code}' --connect-timeout 3 --max-time 6 -k --pinnedpubkey "$PIN" \
    "https://$HOST:$API_PORT/healthz" 2>/dev/null) || rc=$?
  if [ "$rc" = "0" ]; then
    ok "API reachable from this machine (https://$HOST:$API_PORT, /healthz $code)"
  elif [ "$rc" = "90" ]; then
    fail "PIN MISMATCH between this machine and $HOST:$API_PORT: the key presented on this path is not the node's ($PIN). Something in between presents another certificate — do not send a token over this path."
  else
    warn "API not reachable from this machine (curl exit $rc). The node itself checked out over SSH."
    warn "  If this machine is a FeiLian terminal of $HOST, that is the anti-terminal rule working — use:"
    warn "  ssh -L 18443:127.0.0.1:$API_PORT $REMOTE_USER@$HOST   then https://127.0.0.1:18443/ui/"
  fi
}

main() {
  REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
  cd "$REPO_ROOT"

  HOST="${1:-}"
  [ -n "$HOST" ] || { echo "usage: $0 <host>" >&2; exit 1; }
  REMOTE_USER="${REMOTE_USER:-}"
  [ -n "$REMOTE_USER" ] || { echo "REMOTE_USER is unset (set it, or use make with NODE=<user>@<host>)" >&2; exit 1; }
  GOARCH="${GOARCH:-amd64}"
  TS=$(date -u +%Y%m%d-%H%M%S)
  PULLED_YAML="/tmp/gw-${HOST}-${TS}.yaml"
  UNIT="leap-install-${TS}"
  JOB_DIR="/var/lib/leap/install"
  NODE_LOG="${JOB_DIR}/install-${TS}.log"
  LOCAL_LOG="/tmp/install-${HOST}-${TS}.log"

  # ⛔ HARD RULE printed at the top of every sync — see CLAUDE.md.
  # Subscriptions in the pulled yaml go back to the node verbatim. Do NOT
  # add/remove/rename/reorder entries between pull and push. Each node's
  # subscription set is operator-owned and intentionally different per node.
  printf '\033[1;33m[redeploy] ⛔ subscriptions[] is operator-owned — NEVER edit between pull and push\033[0m\n'

  SSH="ssh -o ConnectTimeout=10 -o StrictHostKeyChecking=no -o BatchMode=yes $REMOTE_USER@$HOST"
  SCP="scp -O -o ConnectTimeout=10 -o StrictHostKeyChecking=no"

  # Worktree-dirty warning: this runs through stage.sh which also warns,
  # but better to surface it before the user has waited 30s for staging.
  # Untracked files do not make the binary -dirty (git describe ignores
  # them), so only tracked changes count.
  DIRTY=$(git -C "$REPO_ROOT" status --porcelain --untracked-files=no 2>/dev/null | head -1 || true)
  if [ -n "$DIRTY" ]; then
    log "WARNING: worktree dirty — staged binary will be tagged -dirty."
    log "         commit first if you want a clean version stamp on the node."
  fi

  # 1. Pull on-node gateway.yaml. Uses NOPASSWD `bash` allowance to read
  # a root-owned file (sudo cat is not on the NOPASSWD list).
  log "pulling /etc/leap/gateway.yaml from $HOST → $PULLED_YAML"
  remote "sudo -n bash -c 'cat /etc/leap/gateway.yaml'" > "$PULLED_YAML" \
    || fail "could not pull on-node gateway.yaml from $HOST (check NOPASSWD bash + sudo perms)"
  [ -s "$PULLED_YAML" ] || fail "pulled gateway.yaml is empty — bailing"
  ok "pulled $(wc -l < "$PULLED_YAML") lines from $HOST"

  # 2. Stage tarball using the pulled yaml.
  log "staging tarball with $PULLED_YAML"
  GATEWAY_YAML="$PULLED_YAML" GOARCH="$GOARCH" "$REPO_ROOT/scripts/stage.sh" >/tmp/stage-$HOST-$TS.log 2>&1 \
    || { tail -20 /tmp/stage-$HOST-$TS.log >&2; fail "stage.sh failed (full log: /tmp/stage-$HOST-$TS.log)"; }
  TARBALL="$REPO_ROOT/build/leap-stage.tgz"
  [ -f "$TARBALL" ] || fail "expected $TARBALL but it's not there"
  ok "staged $(du -h "$TARBALL" | cut -f1)"

  # 3. Ship + install, detached (see header).
  log "pushing tarball to $HOST"
  $SCP "$TARBALL" "$REMOTE_USER@$HOST:/tmp/" >/dev/null

  log "starting install.sh on $HOST as $UNIT (detached; node log $NODE_LOG)"
  launch_detached "$INSTALL_JOB"
  wait_for_job
  tail -50 "$LOCAL_LOG"
  [ "$JOB_EXIT" = "0" ] || fail "install.sh exited $JOB_EXIT on $HOST — see $LOCAL_LOG"
  ok "install.sh finished on $HOST (log: $LOCAL_LOG)"
  remote "sudo -n bash -c 'rm -f ${JOB_DIR}/${UNIT}.sh'" 2>/dev/null || true

  # 4. Verify post-install, from the node itself.
  api_listen
  log "verifying $HOST API on the node (https://$API_HOST:$API_PORT over SSH)"
  node_verify
  ok "$HOST is on gateway_version=$VER  services=$SVC"
  ok "API TLS pin: $PIN"
  log "  put it in local.mk as  LEAP_TLS_PIN = $PIN  (saves an SSH call per make status/health/nodes)"

  # 5. And from here, where only a pin mismatch is fatal.
  operator_probe

  ok "redeploy-full done for $HOST. yaml backup on the node at /etc/leap/gateway.yaml.bak.<ts>"
}

if [ "${BASH_SOURCE[0]}" = "$0" ]; then
  main "$@"
fi

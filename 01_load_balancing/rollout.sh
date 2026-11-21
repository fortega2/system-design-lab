#!/usr/bin/env bash
# Rolling deploy: replace the app replicas one at a time, never below N in
# rotation. Compose cannot do this (update_config is Swarm-only; it recreates
# every replica at once).
#
#   make rollout PHASE=01_load_balancing [STOP_GRACE=30]
#
# New replicas take the current environment, so knobs passed here are the
# "new version" (e.g. SHUTDOWN_DELAY=10s).
set -euo pipefail

compose=(podman compose -f "$(dirname -- "$0")/compose.yaml")
grace=${STOP_GRACE:-30}
start=$(date +%s.%N)

log() { awk -v now="$(date +%s.%N)" -v t0="$start" -v msg="$*" 'BEGIN { printf "+%5.1fs %s\n", now - t0, msg }'; }

up_servers() {
  curl -fs http://127.0.0.1:8405/metrics |
    grep -c '^haproxy_server_status{proxy="app",.*state="UP"} 1$' || true
}

# Waits (up to 60 s) until HAProxy has exactly $1 servers UP.
wait_up() {
  for _ in {1..120}; do
    (($(up_servers) == $1)) && return 0
    sleep 0.5
  done
  log "timeout waiting for $1 servers UP: aborting"
  exit 1
}

# Waits (up to 60 s) until HAProxy has checked $1 (ip:port) and has it UP. A
# server found by DNS shows UP before any check, so the count alone is not enough.
wait_checked() {
  for _ in {1..120}; do
    curl -fs 'http://127.0.0.1:8405/stats;csv' |
      awk -F, -v a="$1" '$1 == "app" && $74 == a && $18 == "UP" && $37 ~ /L7OK/ { ok = 1 } END { exit !ok }' &&
      return 0
    sleep 0.5
  done
  log "timeout waiting for a passed health check on $1: aborting"
  exit 1
}

mapfile -t old < <("${compose[@]}" ps -q app)
n=${#old[@]}
((n > 0)) || { echo "no app replicas running: make up first" >&2; exit 1; }
declare -A known
for id in "${old[@]}"; do known[$id]=1; done
wait_up "$n"
log "rollout of $n replicas (STOP_GRACE=${grace}s)"

for id in "${old[@]}"; do
  "${compose[@]}" up -d --no-deps --no-recreate --scale "app=$((n + 1))" app >/dev/null 2>&1
  new=
  for c in $("${compose[@]}" ps -q app); do [[ -n ${known[$c]:-} ]] || new=$c; done
  [[ -n $new ]] || { log "no new replica appeared: aborting"; exit 1; }
  known[$new]=1
  log "started $(podman inspect -f '{{.Name}}' "$new")"
  for _ in {1..120}; do
    [[ $(podman inspect -f '{{.State.Health.Status}}' "$new") == healthy ]] && break
    sleep 0.5
  done
  ip=$(podman inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' "$new")
  wait_checked "$ip:8080"
  name=$(podman inspect -f '{{.Name}}' "$id")
  log "new replica ($ip) passed HAProxy's check, stopping $name"
  podman stop -t "$grace" "$id" >/dev/null
  log "$name exited"
  podman rm "$id" >/dev/null
  wait_up "$n"
  log "$name out of rotation"
done
log "rollout done: $(up_servers) UP"

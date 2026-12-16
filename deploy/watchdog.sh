#!/bin/sh
# Restarts go-monitor when its scheduler stops finishing task runs, and says so
# on Discord. In April 2026 the app process died while Docker still reported it
# "Up", so nothing restarted it for 8 months. Run from cron on the host:
#   */5 * * * * /opt/go-monitor/deploy/watchdog.sh >> /var/log/go-monitor-watchdog.log 2>&1
# Needs ALERT_WEBHOOK_URL (a Discord webhook) in /opt/go-monitor/.env.
# To stop the app on purpose without the watchdog bringing it back:
#   touch /opt/go-monitor/.watchdog-off
set -u
cd /opt/go-monitor || exit 1
[ -e .watchdog-off ] && exit 0

ALERT_WEBHOOK_URL=$(sed -n 's/^ALERT_WEBHOOK_URL=//p' .env | tr -d '"')
COMPOSE="docker compose -f docker-compose.prod.yml"
CONTAINER=go-monitor-app-1
GRACE_SECONDS=90        # the app itself answers "starting" for its first 5 minutes
COOLDOWN_SECONDS=1800   # at most one restart per 30 minutes; after that, alert only
STATE=/var/tmp/go-monitor-watchdog
now=$(date +%s)

alert() {
  echo "$(date -u +%FT%TZ) $1"
  [ -n "$ALERT_WEBHOOK_URL" ] || return 0
  msg=$(printf '%s' "go-monitor watchdog: $1" | tr -d '"\\' | tr -s '[:cntrl:]' ' ' | cut -c1-300)
  curl -fsS -m 10 -H 'Content-Type: application/json' \
    -d "{\"content\":\"$msg\"}" "$ALERT_WEBHOOK_URL" >/dev/null || echo "alert post failed"
}

status=$(docker inspect -f '{{.State.Status}} {{.RestartCount}} {{.State.StartedAt}}' "$CONTAINER" 2>/dev/null)
if [ -z "$status" ]; then
  reason="container $CONTAINER does not exist"
else
  set -- $status
  state=$1 restarts=$2
  started=$(date -d "$3" +%s 2>/dev/null || echo 0)
  last_restarts=$(cat "$STATE.restarts" 2>/dev/null || echo "$restarts")
  echo "$restarts" > "$STATE.restarts"
  if [ "$restarts" -gt "$last_restarts" ]; then
    alert "the app crashed and Docker restarted it ($restarts restarts so far)."
  fi
  if [ "$state" = running ] && [ $((now - started)) -lt "$GRACE_SECONDS" ]; then
    exit 0
  fi
  health=$(curl -sS --fail-with-body -m 10 http://127.0.0.1:6060/healthz 2>&1) && exit 0
  reason="state $state, health check failed: $health"
fi

last_restart=$(cat "$STATE.last-restart" 2>/dev/null || echo 0)
if [ $((now - last_restart)) -lt "$COOLDOWN_SECONDS" ]; then
  alert "$reason. Already restarted in the last 30 minutes, so not again. Needs a look."
  exit 0
fi
echo "$now" > "$STATE.last-restart"
alert "$reason. Recreating the app container."
$COMPOSE up -d --force-recreate app || alert "docker compose up failed. Needs a look."

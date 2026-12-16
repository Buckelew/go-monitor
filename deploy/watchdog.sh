#!/bin/sh
# Restarts go-monitor when it stops completing task runs, and says so on Discord.
# In April 2026 the app process died while Docker still reported it "Up", so
# nothing restarted it for 8 months. Run from cron on the host every 5 minutes:
#   */5 * * * * /opt/go-monitor/deploy/watchdog.sh >> /var/log/go-monitor-watchdog.log 2>&1
# Needs ALERT_WEBHOOK_URL (a Discord webhook) in /opt/go-monitor/.env.
set -u
cd /opt/go-monitor || exit 1
ALERT_WEBHOOK_URL=$(sed -n 's/^ALERT_WEBHOOK_URL=//p' .env | tr -d '"')
COMPOSE="docker compose -f docker-compose.prod.yml"
GRACE_SECONDS=600

alert() {
  echo "$(date -u +%FT%TZ) $1"
  [ -n "$ALERT_WEBHOOK_URL" ] || return 0
  curl -sS -m 10 -H 'Content-Type: application/json' \
    -d "{\"content\":\"go-monitor watchdog: $1\"}" "$ALERT_WEBHOOK_URL" >/dev/null
}

started=$(docker inspect -f '{{.State.StartedAt}}' go-monitor-app-1 2>/dev/null)
if [ -n "$started" ]; then
  age=$(( $(date +%s) - $(date -d "$started" +%s) ))
  [ "$age" -lt "$GRACE_SECONDS" ] && exit 0
fi

health=$(curl -fsS -m 10 http://127.0.0.1:6060/healthz 2>&1) && exit 0
health=$(printf '%s' "$health" | tr -d '"\\' | tr '\n' ' ' | cut -c1-200)

alert "health check failed ($health). Recreating the app container."
$COMPOSE up -d --force-recreate app || alert "docker compose up failed, needs a look."

#!/usr/bin/env bash
# Runs the integration tests (docker-compose.test.yml), posts the test output to
# Slack when SLACK_WEBHOOK_URL is set, and exits with the tests' status code:
# 0 = all tests passed, non-zero = failure.
set -uo pipefail
cd "$(dirname "$0")"

# Load LOCALSTACK_AUTH_TOKEN / SLACK_WEBHOOK_URL from .env when running locally.
if [ -f .env ]; then set -a; . ./.env; set +a; fi

COMPOSE=(docker compose -f docker-compose.test.yml -p cloud-hw-go-tests)

"${COMPOSE[@]}" up --build --attach tests --exit-code-from tests
STATUS=$?

LOG_FILE="$(mktemp)"
"${COMPOSE[@]}" logs --no-color --no-log-prefix tests > "$LOG_FILE" 2>&1 || true

if [ "$STATUS" -ne 0 ]; then
  echo "---- last LocalStack / API log lines (for debugging) ----"
  "${COMPOSE[@]}" logs --no-color --tail 25 localstack api || true
fi
"${COMPOSE[@]}" down -v --remove-orphans > /dev/null 2>&1 || true

if [ "$STATUS" -eq 0 ]; then
  echo "✅ All tests passed"
else
  echo "❌ Tests failed (exit code $STATUS)"
fi

# ---- send the test output to Slack ----
if [ -n "${SLACK_WEBHOOK_URL:-}" ]; then
  PAYLOAD="$(python3 - "$STATUS" "$LOG_FILE" <<'PY'
import json, os, sys

status, path = int(sys.argv[1]), sys.argv[2]
log = open(path, encoding="utf-8", errors="replace").read().strip()
if not log:
    log = "(no test output: the stack failed to start, see the run logs)"
passed = sum(1 for line in log.splitlines() if line.lstrip().startswith("--- PASS"))
failed = sum(1 for line in log.splitlines() if line.lstrip().startswith("--- FAIL"))
if len(log) > 3500:                      # keep the message a readable size
    log = "...(truncated)...\n" + log[-3500:]
for a, b in (("&", "&amp;"), ("<", "&lt;"), (">", "&gt;")):   # Slack escaping
    log = log.replace(a, b)

head = ":white_check_mark: Tests passed" if status == 0 else f":x: Tests failed (exit {status})"
env = os.environ
if env.get("GITHUB_ACTIONS"):
    url = f"{env['GITHUB_SERVER_URL']}/{env['GITHUB_REPOSITORY']}/actions/runs/{env['GITHUB_RUN_ID']}"
    where = (f"`{env['GITHUB_REPOSITORY']}` • branch `{env.get('GITHUB_REF_NAME', '')}` • "
             f"commit `{env.get('GITHUB_SHA', '')[:7]}` • {env.get('GITHUB_EVENT_NAME', '')} "
             f"by {env.get('GITHUB_ACTOR', '')} • <{url}|View run>")
else:
    where = "local run"
text = f"{head} ({passed} passed, {failed} failed)\n{where}\n```{log}```"
print(json.dumps({"text": text}))
PY
)"
  if curl -fsS -X POST -H 'Content-Type: application/json' --data "$PAYLOAD" "$SLACK_WEBHOOK_URL" > /dev/null; then
    echo "Posted test output to Slack."
  else
    echo "WARNING: could not post to Slack." >&2
  fi
else
  echo "SLACK_WEBHOOK_URL is not set; skipping Slack."
fi

rm -f "$LOG_FILE"
exit "$STATUS"

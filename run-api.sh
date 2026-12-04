#!/usr/bin/env bash
# Starts LocalStack + the API (docker-compose.yml) and keeps them running
# until you press Ctrl+C. Then the containers are stopped and removed.
set -euo pipefail
cd "$(dirname "$0")"

trap 'echo; echo "Stopping the stack..."; docker compose down' EXIT

echo "Starting stack. API: http://localhost:${PORT:-8080}  (press Ctrl+C to stop)"
docker compose up --build

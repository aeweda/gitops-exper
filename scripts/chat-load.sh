#!/usr/bin/env bash
# Keeps the model busy with chats through an environment's web, to watch KEDA
# scale it on CPU. Usage: scripts/chat-load.sh <env> [chats at once] [seconds]
# (make chat-load ENV=staging CHATS=6 DURATION=150)
# Watch: kubectl -n <env> get hpa keda-hpa-model-predictor -w
set -euo pipefail

env="${1:?usage: $0 <env> [chats at once] [seconds]}"
chats="${2:-6}"
seconds="${3:-150}"
context="${CONTEXT:-k3d-gitops-lab}"
port=18091

kubectl --context "$context" -n "$env" port-forward service/web "$port:8080" >/dev/null 2>&1 &
pf=$!
trap 'kill "$pf" 2>/dev/null' EXIT
for _ in $(seq 1 20); do
  curl -fsS -o /dev/null "http://127.0.0.1:$port/healthz" 2>/dev/null && break
  sleep 1
done

end=$((SECONDS + seconds))
chat() {
  while ((SECONDS < end)); do
    curl -sS -m 150 -o /dev/null -w '%{http_code}\n' -H 'Content-Type: application/json' \
      -d '{"messages":[{"role":"user","content":"Write a long story about a cube."}]}' \
      "http://127.0.0.1:$port/api/chat" || echo failed
  done
}
echo "Running $chats chats at once in $env for ${seconds}s..."
for _ in $(seq 1 "$chats"); do chat & done | sort | uniq -c | sed 's/^/  HTTP /'

#!/usr/bin/env bash
# Queues jobs through an environment's web, to watch KEDA scale the worker.
# Usage: scripts/load.sh <env> [jobs]   (make load ENV=staging JOBS=200)
# Watch: kubectl -n <env> get scaledobject,hpa,deployment/worker -w
set -euo pipefail

env="${1:?usage: $0 <env> [jobs]}"
jobs="${2:-200}"
context="${CONTEXT:-k3d-gitops-lab}"
port=18090

kubectl --context "$context" -n "$env" port-forward service/web "$port:8080" >/dev/null 2>&1 &
pf=$!
trap 'kill "$pf" 2>/dev/null' EXIT
for _ in $(seq 1 20); do
  curl -fsS -o /dev/null "http://127.0.0.1:$port/healthz" 2>/dev/null && break
  sleep 1
done

seq 1 "$jobs" | xargs -P 10 -I{} curl -fsS -o /dev/null -X POST \
  -H 'Content-Type: application/json' -d '{"input":"load {}"}' "http://127.0.0.1:$port/api/jobs"
echo "Queued $jobs jobs in $env."

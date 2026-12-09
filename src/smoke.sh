#!/usr/bin/env bash
# Smoke-tests the service images the way OpenShift runs them: read-only root
# filesystem, arbitrary UID, group 0. It runs the unit tests, builds the
# images, starts web, api, worker and Valkey with compose.yaml, and checks:
#   1. every health endpoint answers and the hardening really applies,
#   2. a job goes from web through api to worker and gets its result,
#   3. a job that always fails is retried, then dead-lettered,
#   4. a job whose worker is killed mid-job is finished by another worker.
#
# Usage: src/smoke.sh          (KEEP=1 leaves the containers running afterwards)
set -euo pipefail
cd "$(dirname "$0")"

WEB="http://127.0.0.1:${WEB_PORT:-18080}"
API="http://127.0.0.1:${API_PORT:-18081}"
WORKER="http://127.0.0.1:${WORKER_PORT:-18082}"
FAILING=gitops-lab-smoke-failing-worker
DOOMED=gitops-lab-smoke-doomed-worker

compose() { docker compose -f compose.yaml "$@"; }
fail() {
  echo "FAIL: $*" >&2
  compose logs --no-color --tail 50 >&2 || true
  exit 1
}
# shellcheck disable=SC2329 # called by the EXIT trap
cleanup() {
  docker rm -f "$FAILING" "$DOOMED" >/dev/null 2>&1 || true
  if [[ "${KEEP:-0}" != 1 ]]; then compose down --volumes --remove-orphans >/dev/null 2>&1 || true; fi
}
trap cleanup EXIT

wait_for() { # url
  for _ in $(seq 1 30); do
    curl -fsS "$1" >/dev/null 2>&1 && return 0
    sleep 1
  done
  fail "$1 did not answer within 30s"
}

queue_job() { # input; prints the job id
  local job id
  job=$(curl -fsS -X POST -H 'Content-Type: application/json' -d "{\"input\":\"$1\"}" "$WEB/api/jobs") || fail "POST /api/jobs"
  id=$(sed -nE 's/.*"id":"([a-z0-9]+)".*/\1/p' <<<"$job")
  [[ -n "$id" ]] || fail "POST /api/jobs returned $job"
  echo "$id"
}

wait_job() { # id, text the job must contain, seconds; prints the job
  local job=""
  for _ in $(seq 1 $(($3 * 2))); do
    job=$(curl -fsS "$WEB/api/jobs/$1") || fail "GET /api/jobs/$1"
    if [[ "$job" == *"$2"* ]]; then
      echo "$job"
      return 0
    fi
    sleep 0.5
  done
  fail "job $1 did not reach $2 within $3s; last seen: $job"
}

valkey() { compose exec -T valkey valkey-cli --no-auth-warning -a smoke-test-only "$@"; }

echo "== unit tests"
for svc in api worker web; do
  docker build --quiet --target test "$svc" >/dev/null || fail "$svc unit tests"
  echo "ok   $svc"
done

echo "== start (read-only, UID 1000690000, GID 0)"
compose --progress quiet up --build --detach || fail "compose up"

for url in "$WEB/healthz" "$API/healthz" "$API/readyz" "$WORKER/healthz" "$WORKER/readyz"; do
  wait_for "$url"
  echo "ok   $url"
done

echo "== hardening applied"
for svc in valkey api worker web; do
  id=$(compose ps --quiet "$svc")
  [[ -n "$id" ]] || fail "$svc is not running"
  settings=$(docker inspect --format '{{.Config.User}} read_only={{.HostConfig.ReadonlyRootfs}}' "$id")
  [[ "$settings" == "1000690000:0 read_only=true" ]] || fail "$svc runs with $settings"
  echo "ok   $svc: $settings"
done

echo "== web -> api -> valkey -> worker"
env_json=$(curl -fsS "$WEB/env.json") || fail "web /env.json"
[[ "$env_json" == *'"env":"smoke"'* ]] || fail "web /env.json returned $env_json"
echo "ok   web reports env smoke"

version=$(curl -fsS "$WEB/api/version") || fail "api /version through web"
[[ "$version" == *'"version":"smoke"'* ]] || fail "api /version through web returned $version"
echo "ok   web proxies to api: $version"

id=$(queue_job hello)
want=$(printf 'hello' | sha256sum | cut -d' ' -f1)
job=$(wait_job "$id" '"status":"done"' 15)
[[ "$job" == *"\"result\":\"$want\""* ]] || fail "job $id finished with the wrong result: $job"
echo "ok   worker finished job $id"

echo "== retries: a job that always fails"
compose stop worker >/dev/null 2>&1
compose --progress quiet run --detach --name "$FAILING" -e FAIL_RATE=1 worker >/dev/null || fail "start failing worker"
id=$(queue_job always-fails)
job=$(wait_job "$id" '"status":"failed"' 30)
[[ "$job" == *'"attempts":"3"'* ]] || fail "job $id was dead-lettered after the wrong number of attempts: $job"
[[ "$(valkey XLEN jobs:dead)" == 1 ]] || fail "dead-letter stream does not hold the job"
echo "ok   job $id tried 3 times, then dead-lettered"
docker rm -f "$FAILING" >/dev/null

echo "== retries: the worker dies mid-job"
compose --progress quiet run --detach --name "$DOOMED" -e WORK_DURATION=60s -e RETRY_AFTER=61s worker >/dev/null || fail "start doomed worker"
id=$(queue_job survives-a-crash)
wait_job "$id" '"status":"processing"' 15 >/dev/null
docker kill "$DOOMED" >/dev/null # SIGKILL: no chance to finish or hand the job back
compose start worker >/dev/null 2>&1
job=$(wait_job "$id" '"status":"done"' 30)
[[ "$job" == *'"attempts":"2"'* ]] || fail "job $id finished after the wrong number of attempts: $job"
echo "ok   job $id finished by another worker on attempt 2"

[[ "$(valkey XLEN jobs)" == 0 ]] || fail "stream still holds jobs: $(valkey XRANGE jobs - +)"
echo "PASS"

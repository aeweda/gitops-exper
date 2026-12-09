#!/usr/bin/env bash
# OpenShift compatibility: runs staging's services and model under a random high
# UID in group 0 (like restricted-v2), after checking that a root-only image
# fails. The model must answer a chat, and a job must flow web -> api -> valkey
# -> worker. Cleans up either way.
# Usage: scripts/test-arbitrary-uid.sh <kube-context>
set -euo pipefail
cd "$(dirname "$0")/.."
# shellcheck source=versions.env
source versions.env

context="${1:?usage: $0 <kube-context>}"
ns=uidtest
uid=1000690000

kc() { kubectl --context "$context" "$@"; }
build() { docker run --rm --quiet --user "$(id -u):$(id -g)" -v "$PWD:/repo:ro" -w /repo "$KUSTOMIZE_IMAGE" build "$1"; }
step() { printf '\n== %s\n' "$*"; }
fail() {
  echo "FAIL: $*" >&2
  kc -n "$ns" get pods -o wide >&2 || true
  exit 1
}
# shellcheck disable=SC2329 # called by the EXIT trap
cleanup() {
  for p in "${pf:-}" "${pf_model:-}"; do
    [[ -n "$p" ]] && { kill "$p" 2>/dev/null || true; }
  done
  kc delete namespace "$ns" --ignore-not-found --wait=true --timeout=120s >/dev/null 2>&1 || true
}

trap cleanup EXIT

step "Namespace $ns (restricted Pod Security profile enforced)"
kc create namespace "$ns" --dry-run=client -o yaml |
  kc label --local -f - pod-security.kubernetes.io/enforce=restricted pod-security.kubernetes.io/enforce-version=latest -o yaml |
  kc apply -f - >/dev/null
echo "ok   namespace"

step "Self-check: an image that assumes root must fail under UID $uid"
build scripts/arbitrary-uid/self-check | kc apply -f - >/dev/null
if kc -n "$ns" rollout status deployment root-only --timeout=60s >/dev/null 2>&1; then
  fail "root-only became Ready under UID $uid; this test cannot catch UID problems"
fi
reason="$(kc -n "$ns" get pods -l app.kubernetes.io/name=root-only -o jsonpath='{.items[0].status.containerStatuses[0].state.waiting.reason}/{.items[0].status.containerStatuses[0].lastState.terminated.reason}')"
logs="$(kc -n "$ns" logs deployment/root-only --tail=50 2>/dev/null || true)"
why="$(grep -m1 -iE 'permission denied|not permitted' <<<"$logs" || true)"
echo "ok   root-only did not become Ready (${reason:-not ready}): ${why:-no log line}"
kc -n "$ns" delete deployment root-only --wait=false >/dev/null

step "Staging's services under UID $uid, group 0"
build scripts/arbitrary-uid | kc apply -f - >/dev/null
for deployment in valkey api worker web; do
  kc -n "$ns" rollout status deployment "$deployment" --timeout=240s >/dev/null ||
    fail "$deployment did not become Ready under UID $uid"
  ids="$(kc -n "$ns" get pods -l app.kubernetes.io/name="$deployment" \
    -o jsonpath='{.items[0].spec.securityContext.runAsUser}:{.items[0].spec.securityContext.runAsGroup}')"
  [[ "$ids" == "$uid:0" ]] || fail "$deployment runs as $ids, not $uid:0"
  echo "ok   $deployment Ready as $ids"
done

step "The model under UID $uid"
kc -n "$ns" wait --for=condition=Ready inferenceservice/model --timeout=300s >/dev/null ||
  fail "the model did not become Ready under UID $uid"
ids="$(kc -n "$ns" get pods -l serving.kserve.io/inferenceservice=model \
  -o jsonpath='{.items[0].spec.securityContext.runAsUser}:{.items[0].spec.securityContext.runAsGroup}')"
[[ "$ids" == "$uid:0" ]] || fail "the model runs as $ids, not $uid:0"
kc -n "$ns" port-forward service/model-predictor 18097:80 >/dev/null 2>&1 &
pf_model=$!
for _ in $(seq 1 20); do curl -fsS -o /dev/null http://127.0.0.1:18097/health 2>/dev/null && break; sleep 1; done
curl -fsS -m 60 -o /dev/null -H 'Content-Type: application/json' \
  -d '{"messages":[{"role":"user","content":"Say hi"}],"max_tokens":8}' \
  http://127.0.0.1:18097/v1/chat/completions || fail "the model did not answer a chat"
kill "$pf_model" 2>/dev/null || true
echo "ok   model Ready as $ids and answering"

step "A job from web to worker"
kc -n "$ns" port-forward service/web 18098:8080 >/dev/null 2>&1 &
pf=$!
for _ in $(seq 1 20); do curl -fsS -o /dev/null http://127.0.0.1:18098/healthz 2>/dev/null && break; sleep 1; done
job="$(curl -fsS -X POST -H 'Content-Type: application/json' -d '{"input":"arbitrary uid"}' http://127.0.0.1:18098/api/jobs)" ||
  fail "web did not accept a job"
id="$(sed -nE 's/.*"id":"([a-z0-9]+)".*/\1/p' <<<"$job")"
for _ in $(seq 1 20); do
  job="$(curl -fsS "http://127.0.0.1:18098/api/jobs/$id" || true)"
  [[ "$job" == *'"status":"done"'* ]] && break
  sleep 1
done
[[ "$job" == *'"status":"done"'* ]] || fail "job $id did not finish: $job"
echo "ok   job $id done"

echo
echo "PASS: every workload runs under an arbitrary UID in group 0"

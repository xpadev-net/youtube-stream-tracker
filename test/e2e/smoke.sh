#!/usr/bin/env bash
# kind e2e smoke test. Assumes: kind cluster is up, images stream-monitor-{gateway,worker}:e2e
# are loaded, kubectl/helm/jq/curl available.
# Usage: test/e2e/smoke.sh [networkpolicy]   (second mode enables the NetworkPolicy chart option)
set -Eeuo pipefail

NS=${NS:-sm-e2e}
RELEASE=${RELEASE:-sm}
TAG=${IMAGE_TAG:-e2e}
API_KEY=e2e-api-key-0123456789
MODE=${1:-default}
ART=${ARTIFACT_DIR:-e2e-artifacts}
mkdir -p "$ART"

log() { echo "[e2e] $*"; }
fail() { echo "[e2e] FAIL: $*" >&2; exit 1; }

dump() {
  set +e
  log "collecting diagnostics into $ART"
  kubectl get all,networkpolicy,streammonitors -n "$NS" -o wide >"$ART/resources.txt" 2>&1
  kubectl describe pods -n "$NS" >"$ART/describe-pods.txt" 2>&1
  kubectl get pods -n "$NS" -o yaml >"$ART/pods.yaml" 2>&1
  kubectl get streammonitors -n "$NS" -o yaml >"$ART/streammonitors.yaml" 2>&1
  kubectl get events -n "$NS" --sort-by=.lastTimestamp >"$ART/events.txt" 2>&1
  for p in $(kubectl get pods -n "$NS" -o name); do
    kubectl logs -n "$NS" "$p" --all-containers --tail=500 >"$ART/logs-${p#pod/}.txt" 2>&1
  done
  [ -n "${PF_PID:-}" ] && kill "$PF_PID" 2>/dev/null
}
trap 'rc=$?; [ $rc -ne 0 ] && dump; [ -n "${PF_PID:-}" ] && kill "$PF_PID" 2>/dev/null; exit $rc' EXIT

HELM_ARGS=(
  --namespace "$NS" --create-namespace
  --set gateway.image.repository=stream-monitor-gateway --set gateway.image.tag="$TAG"
  --set worker.image.repository=stream-monitor-worker --set worker.image.tag="$TAG"
  --set secrets.apiKey="$API_KEY"
  --set secrets.internalApiKey=e2e-internal-key-0123456789
  --set secrets.webhookSigningKey=e2e-signing-key-0123456789
)
if [ "$MODE" = networkpolicy ]; then
  HELM_ARGS+=(--set networkPolicy.enabled=true)
fi

log "installing chart (mode=$MODE)"
helm install "$RELEASE" helm/stream-monitor "${HELM_ARGS[@]}" --wait --timeout 3m

log "gateway rollout"
kubectl rollout status deploy -n "$NS" -l app.kubernetes.io/component=gateway --timeout=120s

SVC=$(kubectl get svc -n "$NS" -l app.kubernetes.io/component=gateway -o jsonpath='{.items[0].metadata.name}')
kubectl port-forward -n "$NS" "svc/$SVC" 18080:8080 >"$ART/port-forward.log" 2>&1 &
PF_PID=$!
for i in $(seq 1 30); do curl -fsS localhost:18080/readyz >/dev/null 2>&1 && break; sleep 1; done
curl -fsS localhost:18080/readyz >/dev/null || fail "gateway /readyz not reachable"

api() { # method path [json]
  curl -sS -X "$1" "localhost:18080$2" -H "X-API-Key: $API_KEY" -H 'Content-Type: application/json' ${3:+-d "$3"}
}

status_of() { api GET "/api/v1/monitors/$1" | jq -r '.status // empty'; }

wait_status() { # id timeout want-regex
  local id=$1 t=$2 want=$3 s=""
  for _ in $(seq 1 "$t"); do
    s=$(status_of "$id" || true)
    [[ "$s" =~ $want ]] && { log "monitor $id status=$s"; return 0; }
    sleep 1
  done
  fail "monitor $id status '$s' did not match /$want/ within ${t}s"
}

pod_of() { kubectl get pods -n "$NS" -l "app=stream-monitor,monitor-id=$1" -o jsonpath='{.items[0].metadata.name}' 2>/dev/null; }

STREAM=https://www.youtube.com/watch?v=jfKfPfyJRdk
STREAM_FAR=https://www.youtube.com/watch?v=aaaaaaaaaaa
STREAM_NEAR=https://www.youtube.com/watch?v=bbbbbbbbbbb
CALLBACK=https://example.com/e2e-hook

# --- 1. immediate monitor -------------------------------------------------
log "creating immediate monitor"
resp=$(api POST /api/v1/monitors "$(jq -nc --arg s "$STREAM" --arg c "$CALLBACK" '{stream_url:$s,callback_url:$c}')")
echo "$resp" | tee "$ART/create-immediate.json"
MID=$(echo "$resp" | jq -r .monitor_id)
[ -n "$MID" ] && [ "$MID" != null ] || fail "create monitor failed"

log "waiting for worker pod"
POD=""
for _ in $(seq 1 90); do POD=$(pod_of "$MID" || true); [ -n "$POD" ] && break; sleep 1; done
[ -n "$POD" ] || fail "worker pod for $MID not created"
log "worker pod: $POD"

# Ready, or already exited cleanly (a worker may legitimately finish quickly).
started=0
for _ in $(seq 1 120); do
  pj=$(kubectl get pod -n "$NS" "$POD" -o json)
  if [ "$(echo "$pj" | jq -r '.status.containerStatuses[0].ready // false')" = true ]; then started=1; break; fi
  if [ "$(echo "$pj" | jq -r '.status.containerStatuses[0].state.terminated.exitCode // "none"')" = 0 ]; then started=1; break; fi
  sleep 1
done
[ "$started" = 1 ] || fail "worker pod never became Ready (readOnlyRootFS/non-root start problem?)"

# NetworkPolicy enforcement: the API server ClusterIP is in a private range, so
# the worker must reach it without the policy and must not with it.
if [ "$(kubectl get pod -n "$NS" "$POD" -o jsonpath='{.status.phase}')" = Running ]; then
  if kubectl exec -n "$NS" "$POD" -- nc -w 3 -z 10.96.0.1 443 >/dev/null 2>&1; then reach=1; else reach=0; fi
  if [ "$MODE" = networkpolicy ] && [ "$reach" = 1 ]; then fail "NetworkPolicy not enforced: worker reached 10.96.0.1:443"; fi
  if [ "$MODE" != networkpolicy ] && [ "$reach" = 0 ]; then log "WARN: control connection to 10.96.0.1:443 failed without policy; enforcement check is inconclusive"; fi
  log "egress to private range reachable=$reach (mode=$MODE)"
else
  log "WARN: worker already exited; skipping NetworkPolicy enforcement probe"
fi

# Pod spec hardening is really applied
sc=$(kubectl get pod -n "$NS" "$POD" -o json)
[ "$(echo "$sc" | jq -r '.spec.containers[0].securityContext.readOnlyRootFilesystem')" = true ] || fail "worker readOnlyRootFilesystem not set"
[ "$(echo "$sc" | jq -r '.spec.containers[0].securityContext.runAsNonRoot')" = true ] || fail "worker runAsNonRoot not set"
[ "$(echo "$sc" | jq -r '.spec.automountServiceAccountToken')" = false ] || fail "worker automountServiceAccountToken not false"

# Worker -> gateway callback works (phase leaves "initializing")
wait_status "$MID" 90 '^(waiting|monitoring|completed|error)$'

# Worker may legitimately finish (e.g. stream unavailable) but must not hit fs errors.
sleep 5
if kubectl logs -n "$NS" "$POD" 2>&1 | grep -Ei 'read-only file system|permission denied' ; then
  fail "worker logs show filesystem permission errors"
fi
restarts=$(kubectl get pod -n "$NS" "$POD" -o jsonpath='{.status.containerStatuses[0].restartCount}')
[ "${restarts:-0}" = 0 ] || fail "worker restarted $restarts times"

# --- 2. reservation far in the future: no Pod yet -------------------------
log "creating far-future reservation"
far=$(date -u -d '+3 hours' +%Y-%m-%dT%H:%M:%SZ)
resp=$(api POST /api/v1/monitors "$(jq -nc --arg s "$STREAM_FAR" --arg c "$CALLBACK" --arg t "$far" '{stream_url:$s,callback_url:$c,config:{scheduled_start_time:$t}}')")
echo "$resp" | tee "$ART/create-reservation-far.json"
RID=$(echo "$resp" | jq -r .monitor_id)
[ -n "$RID" ] && [ "$RID" != null ] || fail "create reservation failed"
wait_status "$RID" 30 '^scheduled$'
sleep 10
[ -z "$(pod_of "$RID" || true)" ] || fail "far-future reservation unexpectedly has a Pod"

# --- 3. reservation inside lead time: Pod gets created --------------------
log "creating near reservation (inside lead time)"
near=$(date -u -d '+5 minutes' +%Y-%m-%dT%H:%M:%SZ)
resp=$(api POST /api/v1/monitors "$(jq -nc --arg s "$STREAM_NEAR" --arg c "$CALLBACK" --arg t "$near" '{stream_url:$s,callback_url:$c,config:{scheduled_start_time:$t}}')")
echo "$resp" | tee "$ART/create-reservation-near.json"
NID=$(echo "$resp" | jq -r .monitor_id)
[ -n "$NID" ] && [ "$NID" != null ] || fail "create near reservation failed"
NPOD=""
for _ in $(seq 1 120); do NPOD=$(pod_of "$NID" || true); [ -n "$NPOD" ] && break; sleep 1; done
[ -n "$NPOD" ] || fail "near reservation did not get a worker Pod"
wait_status "$NID" 90 '^(waiting|monitoring|scheduled|completed|error)$'

# --- 4. delete ------------------------------------------------------------
log "deleting monitors"
for id in "$MID" "$RID" "$NID"; do
  code=$(curl -sS -o /dev/null -w '%{http_code}' -X DELETE "localhost:18080/api/v1/monitors/$id" -H "X-API-Key: $API_KEY")
  [[ "$code" =~ ^2 ]] || fail "DELETE $id returned $code"
done
for _ in $(seq 1 60); do
  [ -z "$(kubectl get pods -n "$NS" -l app=stream-monitor -o name)" ] && break; sleep 1
done
[ -z "$(kubectl get pods -n "$NS" -l app=stream-monitor -o name)" ] || fail "worker pods not cleaned up after delete"

log "OK (mode=$MODE)"

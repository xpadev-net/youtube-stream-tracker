#!/usr/bin/env bash
# kind e2e: stream analysis path. Runs a real worker against a self-contained
# fake live HLS stream (ffmpeg-generated: normal, blackout, silence, normal,
# then ENDLIST) and asserts the webhooks arrive at an in-cluster receiver.
#
# yt-dlp/streamlink are faked inside the worker image (test/e2e/hls/Dockerfile)
# so no real YouTube access is needed. Assumes: kind cluster up, images
# stream-monitor-gateway:e2e and stream-monitor-worker:{e2e,e2e-fake} loaded.
set -Eeuo pipefail

NS=${NS:-sm-e2e-hls}
RELEASE=${RELEASE:-sm}
API_KEY=e2e-api-key-0123456789
ART=${ARTIFACT_DIR:-e2e-artifacts}
HERE=$(cd "$(dirname "$0")" && pwd)
mkdir -p "$ART"

log() { echo "[e2e-hls] $*"; }
fail() { echo "[e2e-hls] FAIL: $*" >&2; exit 1; }

dump() {
  set +e
  log "collecting diagnostics into $ART"
  kubectl get all,streammonitors -n "$NS" -o wide >"$ART/resources.txt" 2>&1
  kubectl describe pods -n "$NS" >"$ART/describe-pods.txt" 2>&1
  kubectl get events -n "$NS" --sort-by=.lastTimestamp >"$ART/events.txt" 2>&1
  kubectl get --raw "/api/v1/namespaces/$NS/services/e2e-fixture:8080/proxy/events" >"$ART/webhook-events.json" 2>&1
  for p in $(kubectl get pods -n "$NS" -o name); do
    kubectl logs -n "$NS" "$p" --all-containers --tail=1000 >"$ART/logs-${p#pod/}.txt" 2>&1
  done
}
trap 'rc=$?; [ $rc -ne 0 ] && dump; [ -n "${PF_PID:-}" ] && kill "$PF_PID" 2>/dev/null; exit $rc' EXIT

log "deploying fixture (HLS origin + webhook receiver)"
kubectl create namespace "$NS"
kubectl create configmap e2e-fixture-script -n "$NS" --from-file=fixture_server.py="$HERE/hls/fixture_server.py"
kubectl apply -n "$NS" -f "$HERE/hls/fixture.yaml"
kubectl wait -n "$NS" --for=condition=Ready pod/e2e-fixture --timeout=180s

log "installing chart"
helm install "$RELEASE" helm/stream-monitor --namespace "$NS" \
  --set gateway.image.repository=stream-monitor-gateway --set gateway.image.tag=e2e \
  --set worker.image.repository=stream-monitor-worker --set worker.image.tag=e2e-fake \
  --set secrets.apiKey="$API_KEY" \
  --set secrets.internalApiKey=e2e-internal-key-0123456789 \
  --set secrets.webhookSigningKey=e2e-signing-key-0123456789 \
  --set gateway.environment=e2e \
  --set 'gateway.extraEnv[0].name=UNSAFE_ALLOW_PRIVATE_OUTBOUND' \
  --set-string 'gateway.extraEnv[0].value=true' \
  --wait --timeout 3m
kubectl rollout status deploy -n "$NS" -l app.kubernetes.io/component=gateway --timeout=120s

SVC=$(kubectl get svc -n "$NS" -l app.kubernetes.io/component=gateway -o jsonpath='{.items[0].metadata.name}')
kubectl port-forward -n "$NS" "svc/$SVC" 18081:8080 >"$ART/port-forward-hls.log" 2>&1 &
PF_PID=$!
for _ in $(seq 1 30); do curl -fsS localhost:18081/readyz >/dev/null 2>&1 && break; sleep 1; done
curl -fsS localhost:18081/readyz >/dev/null || fail "gateway /readyz not reachable"

api() { curl -sS -X "$1" "localhost:18081$2" -H "X-API-Key: $API_KEY" -H 'Content-Type: application/json' ${3:+-d "$3"}; }
events() { kubectl get --raw "/api/v1/namespaces/$NS/services/e2e-fixture:8080/proxy/events"; }

STREAM=https://www.youtube.com/watch?v=e2ehlsaaaaa
log "creating monitor"
resp=$(api POST /api/v1/monitors "$(jq -nc --arg s "$STREAM" '{
  stream_url:$s, callback_url:"http://e2e-fixture:8080/webhook",
  config:{check_interval_sec:1, blackout_threshold_sec:4, silence_threshold_sec:4, silence_db_threshold:-50}}')")
echo "$resp" | tee "$ART/create-hls-monitor.json"
MID=$(echo "$resp" | jq -r .monitor_id)
[ -n "$MID" ] && [ "$MID" != null ] || fail "create monitor failed"

# The fixture stream is ~32s long and goes live when the worker first fetches
# the playlist; allow plenty of slack for Pod start-up and slow runners.
WANT=(stream.started alert.blackout alert.blackout_recovered alert.silence alert.silence_recovered stream.ended)
log "waiting for webhooks: ${WANT[*]}"
ok=0
for _ in $(seq 1 240); do
  got=$(events 2>/dev/null | jq -r --arg m "$MID" '[.[] | select(.monitor_id==$m) | .event_type] | join(" ")' 2>/dev/null || true)
  missing=0
  for e in "${WANT[@]}"; do [[ " $got " == *" $e "* ]] || missing=1; done
  [ "$missing" = 0 ] && { ok=1; break; }
  sleep 1
done
events | jq . >"$ART/webhook-events.json" || true
[ "$ok" = 1 ] || fail "missing webhook events; got: ${got:-none}"
log "received: $got"

# Ordering: started < blackout < blackout_recovered, silence after blackout, ended last.
order=$(events | jq -r --arg m "$MID" '[.[] | select(.monitor_id==$m) | .event_type]
  | [index("stream.started"), index("alert.blackout"), index("alert.blackout_recovered"),
     index("alert.silence"), index("alert.silence_recovered"), index("stream.ended")]
  | if . == sort and (unique|length) == 6 then "ordered" else "unordered: \(.)" end')
[ "$order" = ordered ] || fail "unexpected event order: $order"

# Payload sanity: right stream, blackout/silence lasted at least the threshold.
events | jq -e --arg m "$MID" --arg s "$STREAM" '
  [.[] | select(.monitor_id==$m)] as $e
  | all($e[]; .stream_url == $s)
  and ($e | map(select(.event_type=="alert.blackout_recovered"))[0].data.total_duration_sec >= 4)
  and ($e | map(select(.event_type=="alert.silence_recovered"))[0].data.total_duration_sec >= 4)
  and ($e | map(select(.event_type=="stream.ended"))[0].data.reason == "endlist_detected")' >/dev/null \
  || fail "webhook payload assertions failed (see $ART/webhook-events.json)"

log "waiting for monitor to complete"
s=""
for _ in $(seq 1 60); do
  s=$(api GET "/api/v1/monitors/$MID" | jq -r '.status // empty')
  [ "$s" = completed ] && break
  sleep 1
done
[ "$s" = completed ] || fail "monitor status '$s', want completed"

log "OK"

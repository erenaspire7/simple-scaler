#!/usr/bin/env bash
# End-to-end burst on local OrbStack machines:
#   1. clone scaler-golden into scaler-primary (Redis + one worker, via Kamal)
#   2. start simple-scaler
#   3. push a burst of jobs and watch burst servers come and go
#   4. check every job completed exactly once and no burst server is left
#
# Needs: OrbStack, the scaler-golden machine (SPEC.md), state/id_ed25519
# (the key baked into it), Docker, Go.
#   JOBS=400 MS=1500 scripts/e2e-orbstack.sh
#
# Scenarios:
#   FAIL_RATE=0.3   fail 30% of creates after the machine starts (orphans)
#   BOOT_DELAY=45s  imitate a real cloud's snapshot boot time
#   KILL_AT=20      kill -9 the controller N seconds into the load, restart it
set -euo pipefail
cd "$(dirname "$0")/.."

KEY=state/id_ed25519
KAMAL_IMAGE=ghcr.io/basecamp/kamal:v2.12.0
[ -f "$KEY" ] || { echo "missing $KEY: the private key whose public half is in scaler-golden" >&2; exit 1; }

kamal() {
  docker run --rm --network host -v "$PWD:/workdir" -v /var/run/docker.sock:/var/run/docker.sock \
    -v "$PWD/$KEY:/ssh/id_ed25519:ro" "$KAMAL_IMAGE" "$@" --config-file=example/config/deploy.yml
}
ts() { date +%H:%M:%S; }

echo "$(ts) primary"
orb list | awk '{print $1}' | grep -qx scaler-primary || orb clone scaler-golden scaler-primary
orb start scaler-primary >/dev/null
IP=""
until [[ $IP =~ ^[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+$ ]]; do
  IP=$(orb list | awk '$1=="scaler-primary"{print $NF}'); sleep 0.5
done
until nc -z -G 2 "$IP" 22 2>/dev/null; do sleep 0.5; done
echo "$(ts) primary at $IP"

mkdir -p .kamal state
echo "$IP" > .kamal/primary
: > .kamal/burst-hosts
touch .kamal/secrets
sed -e "s/PRIMARY_IP/$IP/g" \
    -e "s/^    boot_delay: .*/    boot_delay: ${BOOT_DELAY:-0s}/" \
    -e "s/^    fail_rate: .*/    fail_rate: ${FAIL_RATE:-0}/" \
    example/scaler.yml > state/scaler.yml
rm -f state/ledger.json

echo "$(ts) kamal setup (Redis accessory + primary worker)"
kamal setup > state/kamal-setup.log 2>&1 || { tail -30 state/kamal-setup.log; exit 1; }

go build -o bin/ ./cmd/...
start_scaler() { bin/simple-scaler -config state/scaler.yml 2>> state/scaler.log & SCALER=$!; }
: > state/scaler.log
start_scaler
trap 'kill $SCALER 2>/dev/null || true' EXIT
sleep 6

echo "$(ts) load"
bin/loadgen -redis "redis://$IP:6379/0" -jobs "${JOBS:-400}" -ms "${MS:-1500}" > state/loadgen.log 2>&1 &
LOADGEN=$!
if [ -n "${KILL_AT:-}" ]; then
  sleep "$KILL_AT"
  echo "$(ts) kill -9 controller (pid $SCALER), restarting"
  kill -9 "$SCALER"; wait "$SCALER" 2>/dev/null || true
  echo "time=$(date +%FT%T) level=WARN msg=\"controller killed by e2e (KILL_AT=$KILL_AT)\"" >> state/scaler.log
  start_scaler
fi
LOAD_STATUS=0
wait "$LOADGEN" || LOAD_STATUS=$?
cat state/loadgen.log | tail -12

echo "$(ts) waiting for burst servers to drain away"
for _ in $(seq 1 120); do
  [ -z "$(orb list | awk '$1 ~ /^burst-/')" ] && break
  sleep 5
done
kill $SCALER 2>/dev/null || true
wait $SCALER 2>/dev/null || true

echo
echo "── controller log (actions) ──"
grep -E 'scaled up|removed|adopting|adopt|killed|failed|budget|holding|ERROR' state/scaler.log || true
echo
LEFT=$(orb list | awk '$1 ~ /^burst-/' | wc -l | tr -d ' ')
echo "burst servers left: $LEFT"
[ "$LEFT" = 0 ] || exit 3
[ "$LOAD_STATUS" = 0 ] || { echo "loadgen reported lost jobs"; exit "$LOAD_STATUS"; }

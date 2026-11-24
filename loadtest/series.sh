#!/usr/bin/env bash
# A series of levels runs, unattended, with both builds interleaved: the
# thesis dataset (loadtest/README.md, "A series"). For each run, in ORDER:
#
#   switch to its build (the Argo CD Application's mode parameter)
#   -> wait until the switch is synced and every pod is ready
#   -> data.py reset -> the signing keys agree
#   -> seed content -> settle -> seed engagement -> settle
#   -> snapshot, which must match the series' reference start data
#   -> run.sh (PROFILE=levels) -> settle -> snapshot
#
# It stops at the first failure and never goes on to the next step; a run
# that has started is left to the analysis to judge (export_runs.py,
# validity.csv). Run it on the load generator, in tmux, so that nothing
# depends on the machine it was started from:
#
#   BASE_URL=https://streamy.example/api ./series.sh SERIES_ID [-e NAME=value ...]
#
# The -e settings go to every run alike. Settings, from the environment:
#
#   ORDER       the builds in run order, m (monolith) and s (micro-services):
#               default "m s s m m s s m m s", so that neither build always
#               follows the other
#   FROM        the run to start at, 1-based (default 1), to resume a series
#               stopped by a failure; earlier runs are not touched
#   REFERENCE   the start data every run must hold (default
#               results/SERIES_ID.reference.json); without one, the first
#               run's start snapshot becomes it
#   KEY_ROTATIONS  the times of day (UTC, HH:MM) the signing keys rotate,
#               e.g. "06:27 18:27": a run started within RUN_MINUTES before
#               one would be invalid (export_runs.py, validity), so the run
#               waits, its data seeded, until the rotation has passed
#   RUN_MINUTES how long run.sh takes, for KEY_ROTATIONS (default 150)
#   APP, ARGOCD_NAMESPACE   the Argo CD Application (streamy, argocd)
#   SUT_NAMESPACE, KUBECTL  as data.py
#   K6_PROMETHEUS_RW_SERVER_URL  as run.sh
#
# Everything is logged to results/SERIES_ID.log, and each run is exported to
# out/SERIES_ID/RUN_ID as soon as it ends. The series as a whole is exported
# again at the end, by hand (README, Analysis), to judge its runs together.
set -euo pipefail
cd "$(dirname "$0")"

if [ $# -lt 1 ]; then
  echo "usage: $0 SERIES_ID [-e NAME=value ...]" >&2
  exit 2
fi
series=$1
shift
: "${BASE_URL:?set BASE_URL to the API, e.g. https://streamy.example/api}"
ORDER=${ORDER:-m s s m m s s m m s}
FROM=${FROM:-1}
REFERENCE=${REFERENCE:-results/$series.reference.json}
KEY_ROTATIONS=${KEY_ROTATIONS:-}
RUN_MINUTES=${RUN_MINUTES:-150}
APP=${APP:-streamy}
ARGOCD_NAMESPACE=${ARGOCD_NAMESPACE:-argocd}
NS=${SUT_NAMESPACE:-streamy}
KUBECTL=${KUBECTL:-kubectl}
mkdir -p results
log=results/$series.log
exec > >(tee -a "$log") 2>&1

say() { echo "$(date -u +%FT%TZ) $*"; }
trap 'say "FAILED at line $LINENO: $BASH_COMMAND; the series stops here"' ERR

build_of() {
  case $1 in
    m) echo monolith ;;
    s) echo microservices ;;
    *) echo "ORDER takes m and s, got $1" >&2; return 1 ;;
  esac
}

# The build deployed now: the monolith's Deployment exists only in its mode.
deployed() {
  if $KUBECTL -n "$NS" get deploy "$APP-monolith" >/dev/null 2>&1; then
    echo monolith
  else
    echo microservices
  fi
}

# Every pod of the system under test running and ready; Jobs' finished pods
# are not counted.
all_ready() {
  $KUBECTL -n "$NS" get pods --field-selector=status.phase!=Succeeded -o json | python3 -c '
import json, sys
pods = json.load(sys.stdin)["items"]
bad = [p["metadata"]["name"] for p in pods
       if p["metadata"].get("deletionTimestamp")
       or not any(c["type"] == "Ready" and c["status"] == "True" for c in p["status"].get("conditions", []))]
print(" ".join(bad))
sys.exit(1 if bad or not pods else 0)'
}

wait_ready() {
  local deadline=$((SECONDS + 900))
  until all_ready >/dev/null; do
    if [ $SECONDS -gt $deadline ]; then
      say "pods not ready after 15 minutes: $(all_ready || true)"
      return 1
    fi
    sleep 10
  done
}

# Switches the Application's mode and waits until Argo CD has synced it,
# the other build's pods are gone and every pod is ready. Finished pods do
# not count: the other build's migration hook keeps its Job, and so its
# pod, until that build is synced again (BeforeHookCreation).
switch_to() {
  local want=$1 other
  other=$([ "$want" = monolith ] && echo gateway || echo monolith)
  if [ "$(deployed)" = "$want" ]; then
    say "already on $want"
  else
    say "switching to $want"
    $KUBECTL -n "$ARGOCD_NAMESPACE" patch application "$APP" --type json \
      -p "[{\"op\":\"replace\",\"path\":\"/spec/sources/0/helm/parameters/0/value\",\"value\":\"$want\"}]"
  fi
  local deadline=$((SECONDS + 1800)) state
  while :; do
    state=$($KUBECTL -n "$ARGOCD_NAMESPACE" get application "$APP" -o json | python3 -c '
import json, sys
a = json.load(sys.stdin)
s = a.get("status", {})
params = a["spec"]["sources"][0].get("helm", {}).get("parameters", [])
print(s.get("sync", {}).get("status"), s.get("health", {}).get("status"),
      s.get("operationState", {}).get("phase"), params[0]["value"] if params else "")')
    if [ "$state" = "Synced Healthy Succeeded $want" ] &&
      [ "$(deployed)" = "$want" ] &&
      ! $KUBECTL -n "$NS" get pods -o name --field-selector=status.phase!=Succeeded,status.phase!=Failed |
        grep -q "^pod/$APP-$other-" &&
      all_ready >/dev/null; then
      break
    fi
    if [ $SECONDS -gt $deadline ]; then
      say "switch to $want not done after 30 minutes: $state"
      return 1
    fi
    sleep 15
  done
  say "on $want"
}

jwks() { curl -fsS --max-time 10 "$BASE_URL/auth/.well-known/jwks.json"; }

# The key set is the same from every pod that answers: fetched twenty times
# over the load balancer, the key IDs never differ.
keys_agree() {
  local first="" ids
  for _ in $(seq 20); do
    ids=$(jwks | python3 -c 'import json, sys; print(sorted(k["kid"] for k in json.load(sys.stdin)["keys"]))') ||
      return 1
    first=${first:-$ids}
    [ "$ids" = "$first" ] || return 1
  done
}

# Seconds until the next KEY_ROTATIONS time if it falls within RUN_MINUTES
# (and five minutes' margin) from now, plus two minutes for every pod to
# load the new key; otherwise 0.
rotation_wait() {
  # shellcheck disable=SC2086 # the times are words
  python3 - "$RUN_MINUTES" $KEY_ROTATIONS <<'PY'
import datetime as dt, sys
now = dt.datetime.now(dt.timezone.utc)
window = dt.timedelta(minutes=int(sys.argv[1]) + 5)
for hhmm in sys.argv[2:]:
    h, m = map(int, hhmm.split(":"))
    for day in (0, 1):
        at = now.replace(hour=h, minute=m, second=0, microsecond=0) + dt.timedelta(days=day)
        if now <= at <= now + window:
            print(int((at - now).total_seconds()) + 120)
            sys.exit()
print(0)
PY
}

# A seed must pass every check (seed.js's threshold), and logs any that
# fails with its status and body, since a seed's few thousand requests are
# not in Prometheus.
seed() {
  say "seeding $1"
  k6 run --no-color -q -e BASE_URL="$BASE_URL" -e SEED_PHASE="$1" -e LOG_FAILURES=1 seed.js
}

read -r -a order <<<"$ORDER"
say "series $series: ${#order[@]} runs, order ${order[*]}, from run $FROM, settings: $*"
say "$(k6 version | head -1); $(python3 --version);" \
  "loadtest/ at $(git log -1 --format=%h -- . 2>/dev/null || echo unknown)," \
  "checkout at $(git rev-parse --short HEAD 2>/dev/null || echo unknown)"
declare -A counts=()
for i in "${!order[@]}"; do
  n=$((i + 1))
  build=$(build_of "${order[$i]}")
  counts[${order[$i]}]=$(( ${counts[${order[$i]}]:-0} + 1 ))
  id="$series-$build-${counts[${order[$i]}]}"
  if [ "$n" -lt "$FROM" ]; then
    continue
  fi
  say "run $n/${#order[@]}: $id"

  switch_to "$build"
  python3 data.py reset
  wait_ready
  keys_agree || { say "the pods publish different key sets"; false; }
  seed content
  python3 data.py settle
  seed engagement
  python3 data.py settle
  python3 data.py snapshot "results/$id.data-start.json"
  if [ -e "$REFERENCE" ]; then
    python3 data.py compare "$REFERENCE" "results/$id.data-start.json" ||
      { say "start data differs from $REFERENCE"; false; }
  else
    cp "results/$id.data-start.json" "$REFERENCE"
    say "reference start data: $REFERENCE, from $id"
  fi
  echo '{"failed": ""}' >"results/$id.prep.json"

  wait=$(rotation_wait)
  if [ "$wait" -gt 0 ]; then
    say "the signing keys rotate within the run: waiting $((wait / 60)) minutes"
    sleep "$wait"
    keys_agree || { say "the pods publish different key sets after the rotation"; false; }
  fi

  jwks >"results/$id.jwks-start.json"
  # k6 exits 99 when a threshold is crossed, which a levels run's top levels
  # are expected to do; any other failure stops the series.
  status=0
  ./run.sh "$id" -e PROFILE=levels -e ARCHITECTURE="$build" "$@" || status=$?
  if [ "$status" -ne 0 ] && [ "$status" -ne 99 ]; then
    say "$id: k6 exited $status"
    false
  fi
  jwks >"results/$id.jwks-end.json"
  python3 data.py settle
  python3 data.py snapshot "results/$id.data-end.json"
  # Exported now, while the cluster's Prometheus still holds the run. A
  # failed export does not stop the series: the run is recorded, and can be
  # exported again within Prometheus's retention.
  REFERENCE_SNAPSHOT=$REFERENCE python3 analysis/export_runs.py results "out/$series/$id" "$id" ||
    say "WARNING: exporting $id failed; export it again by hand"
  say "$id done (k6 exit $status)"
done
say "series $series done"

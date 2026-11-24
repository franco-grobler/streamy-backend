#!/usr/bin/env bash
# A campaign of hot-service series, unattended: for each service in
# SERVICES, a series (series.sh) of both builds at LEVELS with that
# service made the hot path (MIX=service, README "Mixes"), then the series
# exported together. Each series is CAMPAIGN-SERVICE, and its runs
# CAMPAIGN-SERVICE-BUILD-N:
#
#   BASE_URL=https://streamy.example/api KEY_ROTATIONS="06:27 18:27" \
#     ./services.sh hot-2
#
# then, when every service is done,
#
#   python3 analysis/hot_services.py out/hot-2
#
# Calibration first, to choose the campaign's level: CALIBRATE=1 runs one
# run per build per service, climbing through LEVELS with short holds, and
# ends a run once a level fails or drops more than STOP_AT of its load,
# past what the lab serves. Not thesis data:
#
#   BASE_URL=... KEY_ROTATIONS="06:27 18:27" CALIBRATE=1 ./services.sh cal-1
#   python3 analysis/calibration.py out/cal-1
#
# Settings, from the environment, besides series.sh's own (calibration's
# defaults in brackets):
#
#   SERVICES   the hot services, in run order (default every one
#              scenarios/service.js has)
#   ORDER      as series.sh (default "m s s m m s": three runs a build;
#              ["m s"])
#   LEVELS     the request rates, comma separated (default 200;
#              [200,300,400,500,600])
#   RAMP       each level's ramp, whole minutes (default 3m; [2m])
#   HOLD       each level held this long, whole minutes (default 25m; [6m])
#   WARMUP     the first part of each hold, left out (default 5m; [2m])
#   STOP_AT    as lib/config.js (default 0, never; [0.05])
#   REFERENCE  the start data every run is checked against (default
#              results/CAMPAIGN.reference.json, the first run's; pass an
#              earlier campaign's to show both started from the same data)
#
# It stops at the first failure, as series.sh does; run it again with
# SERVICES set to the services left, and FROM for the first series' run to
# resume at. Each service is exported with the runs ORDER names; a run added
# later (a rerun, ORDER with a seventh entry) is exported by hand, as
# export_runs.py results out/CAMPAIGN/SERVICE ID...
set -euo pipefail
cd "$(dirname "$0")"

if [ $# -lt 1 ]; then
  echo "usage: $0 CAMPAIGN_ID [-e NAME=value ...]" >&2
  exit 2
fi
campaign=$1
shift
: "${BASE_URL:?set BASE_URL to the API, e.g. https://streamy.example/api}"
SERVICES=${SERVICES:-auth video feed playback search comments engagement users playlists notifications analytics}
if [ "${CALIBRATE:-0}" = 1 ]; then
  ORDER=${ORDER:-m s} LEVELS=${LEVELS:-200,300,400,500,600}
  RAMP=${RAMP:-2m} HOLD=${HOLD:-6m} WARMUP=${WARMUP:-2m} STOP_AT=${STOP_AT:-0.05}
fi
export ORDER=${ORDER:-m s s m m s}
LEVELS=${LEVELS:-200}
RAMP=${RAMP:-3m}
HOLD=${HOLD:-25m}
WARMUP=${WARMUP:-5m}
STOP_AT=${STOP_AT:-0}
export REFERENCE=${REFERENCE:-results/$campaign.reference.json}

minutes() {
  [[ $1 =~ ^[0-9]+m$ ]] || { echo "$2 must be whole minutes, e.g. 6m, got $1" >&2; exit 2; }
  echo "${1%m}"
}
ramp=$(minutes "$RAMP" RAMP)
hold=$(minutes "$HOLD" HOLD)
minutes "$WARMUP" WARMUP >/dev/null
IFS=, read -r -a levels <<<"$LEVELS"
# A run, from jwks-start to jwks-end: k6's setup, each level's ramp and
# hold, the ramp down (1m) and its graceful stop, with room to spare.
# series.sh settles after jwks-end, so settling is outside it.
export RUN_MINUTES=${RUN_MINUTES:-$((${#levels[@]} * (ramp + hold) + 16))}
mkdir -p results
log=results/$campaign.log
exec > >(tee -a "$log") 2>&1

say() { echo "$(date -u +%FT%TZ) $*"; }

read -r -a services <<<"$SERVICES"
read -r -a order <<<"$ORDER"
say "campaign $campaign: ${services[*]}, ${#order[@]} runs each at $LEVELS req/s, each held $HOLD"
first=1
for svc in "${services[@]}"; do
  series=$campaign-$svc
  say "service $svc: series $series"
  # FROM resumes the first series only.
  [ "$first" = 1 ] || export FROM=1
  first=0
  ./series.sh "$series" -e MIX=service -e HOT="$svc" -e LEVELS="$LEVELS" -e LEVEL_RAMP="$RAMP" \
    -e LEVEL_HOLD="$HOLD" -e WARMUP="$WARMUP" -e STOP_AT="$STOP_AT" "$@"

  declare -A counts=()
  ids=()
  for b in "${order[@]}"; do
    counts[$b]=$(( ${counts[$b]:-0} + 1 ))
    build=$([ "$b" = m ] && echo monolith || echo microservices)
    ids+=("$series-$build-${counts[$b]}")
  done
  unset counts
  REFERENCE_SNAPSHOT=$REFERENCE python3 analysis/export_runs.py results "out/$campaign/$svc" "${ids[@]}" ||
    say "WARNING: exporting $series failed; export it again by hand"
  say "service $svc done"
done
say "campaign $campaign done"

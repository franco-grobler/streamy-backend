#!/usr/bin/env bash
# One recorded load-test run: k6 with every output the analysis reads
# (loadtest/analysis/export_runs.py), into results/RUN_ID.*:
#
#   .start .end   UTC times, around the run
#   .args         the -e settings it ran with
#   .log          k6's output
#   .json         k6's summary
#   .csv.gz       every data point, for exact percentiles per endpoint and
#                 per level
#
# Usage, from loadtest/:
#
#   BASE_URL=https://api.example ./run.sh RUN_ID [-e NAME=value ...]
#
# With K6_PROMETHEUS_RW_SERVER_URL set, results also go to that Prometheus
# over remote write. Run it in tmux: a levels run takes about two hours.
set -u
cd "$(dirname "$0")"

if [ $# -lt 1 ]; then
  echo "usage: $0 RUN_ID [-e NAME=value ...]" >&2
  exit 2
fi
id=$1
shift
: "${BASE_URL:?set BASE_URL to the API, e.g. https://streamy.example/api}"
mkdir -p results
if [ -e "results/$id.json" ]; then
  echo "results/$id.json exists: choose a new RUN_ID" >&2
  exit 2
fi

outputs=(-o "csv=results/$id.csv.gz")
if [ -n "${K6_PROMETHEUS_RW_SERVER_URL:-}" ]; then
  export K6_PROMETHEUS_RW_TREND_STATS="${K6_PROMETHEUS_RW_TREND_STATS:-avg,med,p(95),p(99),max}"
  outputs+=(-o experimental-prometheus-rw)
fi

echo "$*" >"results/$id.args"
date -u +%FT%TZ >"results/$id.start"
# Only the tags the analysis groups by: without url, proto and the TLS
# ones, a two-hour run's data points are about half the size.
k6 run --no-color -e BASE_URL="$BASE_URL" -e RUN_ID="$id" "$@" "${outputs[@]}" \
  --system-tags=check,error,error_code,expected_response,group,method,name,scenario,status \
  --summary-export="results/$id.json" main.js 2>&1 | tee "results/$id.log"
status=${PIPESTATUS[0]}
echo "EXIT=$status" >>"results/$id.log"
date -u +%FT%TZ >"results/$id.end"
exit "$status"

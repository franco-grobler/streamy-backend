# Load tests

[k6](https://grafana.com/docs/k6/) scripts that drive Streamy through its
public HTTP API, as a population of viewers and creators would. The same
scripts run against both builds, so a run against the monolith and a run
against the micro-services build differ only in the architecture
(`docs/design/telemetry.md`, "The measurement plan").

They live at the repository root rather than under `deploy/`, because they
belong to the API rather than to any one deployment: they run from a laptop
against Compose or a port-forward, and from inside a cluster through
`deploy/helm/streamy-loadtest`, which mounts this directory into a k6 Job.

```text
loadtest/
  main.js            entry point: every scenario, selected and shaped by env
  seed.js            creates the accounts, channels, videos and engagement the
                     rest use, the same in every run
  data.py            empties the system under test, waits for it to settle,
                     and records what it holds
  profiles.js        smoke, load, stress and levels: executors and thresholds
  scenarios/         one file per behaviour
  lib/               config, HTTP and auth helpers, presigned URL handling,
                     the levels schedule
  fixtures/          sample.mp4, a real 4 s H.264/AAC clip for uploads
  run.sh             one recorded run: every output the analysis reads
  analysis/          CSV tables for the thesis, and the cost crossover
```

## Scenarios

Select with `SCENARIOS` (comma separated; all by default).

| Scenario     | What a VU does                                                                                          | Thesis profile |
| ------------ | ------------------------------------------------------------------------------------------------------- | -------------- |
| `auth`       | Registers (`POST /users`), logs in (`POST /auth/token`), refreshes, reads the JWKS and its own profile  | -              |
| `browse`     | Home, trending and subscription feeds, `/videos`, `/categories`, search and suggest, a video page (stats, comments, related), a channel page | Browse |
| `watch`      | `GET /playback/{id}`, the signed HLS manifest, opens a session, heartbeats every few seconds for `WATCH_SECONDS`, saves the resume position, ends the session | Watch |
| `heartbeats` | The firehose alone: `HEARTBEAT_RATE` heartbeats per second at a constant arrival rate, over long-lived anonymous sessions | Watch |
| `engage`     | Rates a video, comments and likes a comment, subscribes (and sometimes undoes each)                       | Engage         |
| `upload`     | Claims its channel once, `POST /videos`, `PUT`s each part to its presigned URL, completes, publishes      | Publish        |

`heartbeats` is the one that matters most for the comparison: every heartbeat
is a `202` that becomes a `streamy.playback.heartbeat.recorded` event, the
highest-volume subject in the system, and it is driven by arrival rate so the
offered load stays fixed however slowly the server answers. `watch` produces
heartbeats too, as a side effect of realistic viewing (about `VUs / interval`
per second).

Signed-in VUs log in once and keep their token pair, refreshing it before it
expires; logins are deliberately slow (Argon2id), and re-logging in every
iteration would measure the password hasher. About half of browse and watch
traffic is anonymous.

## Profiles

Select with `PROFILE`.

| Profile | Shape                                                                                                     |
| ------- | --------------------------------------------------------------------------------------------------------- |
| `smoke` | 1 VU, 1 iteration per scenario (heartbeats: 2/s for 15 s). Proves every path works; fails on any failed check |
| `load`  | Ramp over `RAMP` to `VUS` split 40/30/15/10/5 across browse/watch/engage/auth/upload, hold for `DURATION`; heartbeats ramp to `HEARTBEAT_RATE`/s |
| `stress`| The load targets stepped up 1x, 2x, 3x, 4x, each held for `DURATION`, to find where thresholds break   |
| `levels`| Fixed total request rates (`LEVELS`), each reached over `LEVEL_RAMP` and held for `LEVEL_HOLD`, every scenario at an arrival rate: for cost curves (below) |

Thresholds (`profiles.js`): under 1% failed requests and 99% passing checks
for load and stress, plus per-endpoint latency budgets by route template, the
tightest on the heartbeat (`p(95)<50ms`, `p(99)<150ms`), since it must answer
without touching the database (`docs/design/playback.md`). Set
`ABORT_ON_FAIL=true` to stop a stress run at the first crossing.

### The live session store's share

Opening a session, a heartbeat and ending a session each wait on the live
session store: with `sessions.store: valkey`, one network round trip per
operation, about 0.2 to 0.7 ms. That cost is the same in the monolith and the
micro-services builds, so on the heartbeat path it can hide the difference
the comparison is after. It is reported apart, never subtracted silently:
the API sends each of those requests' store time as
`Server-Timing: live;dur=<ms>;desc="<store> <n> op(s)"`, and `lib/http.js`
records two trends per route next to `http_req_duration`:

| Metric                                | Holds                                         |
| ------------------------------------- | --------------------------------------------- |
| `streamy_live_store_duration`         | The request's time in the live store          |
| `streamy_req_duration_excluding_live` | `http_req_duration` minus that time            |

Both appear in the summary for the three routes, as average, median, p95 and
p99 (their thresholds are always true; they only make k6 print them). Report the heartbeat as the pair:
the architecture is responsible for the second, Valkey for the first. The
server measures the same share as `streamy.playback.live.duration` (by `op`);
for a baseline without Valkey at all, run one replica with
`sessions.store: memory`.

The thresholds judge `http_req_duration`, Valkey included, since that is what
a player sees.

Every request is tagged `name: "<METHOD> <route template>"`, so results group
by endpoint, not by URL. Requests to routes the build does not serve yet are
counted in `streamy_unimplemented_endpoints`, so a run against a partly
implemented build says what is missing.

### Cost curves: the levels profile

To find where one build becomes cheaper to run than the other, each is driven
through the same fixed request rates and costed at each. `PROFILE=levels`:

- **Offers the same load to both builds.** Every scenario runs at an arrival
  rate (`ramping-arrival-rate`), so a slow build is not offered fewer
  requests, as it would be with VUs that wait for answers. That holds only
  while k6 has a VU free to start each iteration; one it cannot start is
  dropped, and a level that drops 1% or more of its iterations is judged as
  missing its budgets (`MAX_VUS_FACTOR` sets the VUs' headroom). A level is a total
  request rate, split over the scenarios by the mix (`MIX`, Mixes below)
  and turned into iterations with `REQUESTS_PER_ITERATION` (`lib/levels.js`,
  measured from the `load` profile's blend; they belong to the scripts, not
  the server).
- **Holds each level long enough to settle.** Six levels, each ramped over 3
  minutes and held for 15, about two hours in all. Every request is tagged
  with its `level` and `phase` (`ramp`, `warmup`, `steady`, `rampdown`); the
  first `WARMUP` (5 minutes) of each hold, while the autoscaler and caches
  settle, is left out, leaving 10 minutes of steady state per level.
- **Leaves the autoscaler on.** Each level costs what the system under test
  had to request to serve it.

A run's exit status judges the whole run, so one whose top level breaks a
budget exits non-zero; each level is judged on its own steady state by the
analysis.

### Same data in every run

The builds are compared on the same data. Before each levels run the system
under test is emptied and seeded again, so both start from exactly the same
rows and objects, and its contents are recorded before and after:

```sh
python3 data.py reset                     # every table, Valkey, NATS; Garage on a new volume
k6 run -e SEED_PHASE=content seed.js      # 200 accounts, a channel and 5 videos each
python3 data.py settle                    # every video transcoded and published
k6 run -e SEED_PHASE=engagement seed.js   # 5 subscriptions, 10 ratings, 5 comments each
python3 data.py settle                    # until nothing is still being processed
python3 data.py snapshot results/RUN_ID.data-start.json
BASE_URL=... ./run.sh RUN_ID -e PROFILE=levels ...
python3 data.py settle
python3 data.py snapshot results/RUN_ID.data-end.json
```

`data.py` runs where kubectl reaches the cluster, k6 wherever it runs. Every
seeded choice is drawn from a sequence seeded by the account's number
(`lib/random.js`), and titles name the account and video, so the same
settings make the same rows in either build. The run itself is not
replayed: its scenarios choose at random, its accounts follow the VUs, and
the micro-services build processes events later and in a different order,
so the end states are close rather than equal. `data.csv`
(`export_runs.py`) sets both snapshots side by side, per table, database,
bucket and store; queues, dedup records and job tables are marked
bookkeeping, since they differ between the builds by design.

Garage gets a new, empty volume at every reset rather than having its
objects deleted: it keeps a tombstone of each deleted object for a day and
steps over them when it lists, so emptying it made every run slower than
the one before. Same rows and objects is not enough; the stores have to
start from the same state too.

The catalogue the scenarios browse, watch and engage with is every public
video at the start of the run, sorted by title (`lib/catalog.js`), so the
same videos take the same share of the load in both builds.

### A series

The thesis compares the builds over a series of levels runs, five of each,
run back to back on one commit with nothing changed between them.
`series.sh` runs one unattended on the load generator, with the builds
interleaved (`ORDER`, by default `m s s m m s s m m s`) so that neither
always follows the other and the time of day does not line up with the
build. For each run it switches the Argo CD Application's `mode`, waits
until the switch is synced and every pod is ready, resets, checks that every
pod publishes the same signing keys, seeds, snapshots the start data and
compares it with the series' reference (`data.py compare`), runs the levels
profile, and snapshots again. It stops at the first failure; `FROM` resumes
it at a later run. The auth service rotates its signing keys every 12
hours, and a run they rotate during is invalid; with `KEY_ROTATIONS` set to
the rotations' times of day (UTC), a run due to cross one waits, seeded,
until it has passed (`RUN_MINUTES`, 150 by default, is how long a run
takes).

The comparison is across the builds: the reference is the first run's,
whichever build that is. It counts the rows of each domain table and the
objects in each bucket. It leaves out the bookkeeping, which differs by
design (outboxes, applied migrations: one schema in the monolith, one per
service database), and the projections scheduled jobs rebuild, whose row
counts depend on whether the job has run since the seed: each viewer's
affinities (recommendations' decay job, which every new pod runs and then
every hour, forgets the interests below `MinWeight`, a dislike's among
them), trending (every 5 minutes) and co-visitation (every 15), and
analytics' hourly and daily rollups and realtime window. The views,
ratings and raw events they are built from are compared. All are still in
the snapshots, and in `data.csv`.

```sh
BASE_URL=https://streamy.example/api ./series.sh thesis-1 -e LEVELS=40,80,120,160,200,240,280,320
```

The analysis judges the series as a whole (Analysis, below): each run is
valid or not, by rules set before the data exists, and the levels are
judged over the valid runs together.

### Mixes

A level is a total request rate; `MIX` decides what it is made of
(`lib/levels.js`). Every mix is a fixed share of requests per scenario,
the same for both builds and at every level.

- **`measured`** (the default, every series up to thesis-2): the blend of
  the load profile as measured in `monolith-load-3`. That blend follows the
  load profile's own hand-set weights, not any record of real use, and it is
  heavy on writes: for every video view (a `watch` iteration, or a
  `heartbeats` session of 60 heartbeats) about a third of an upload,
  three-quarters of a rating, a comment and a subscription, and nearly
  two-thirds of a sign-up.
- **`youtube`**: per video view, how often viewers do everything else, from
  public YouTube figures where there are any (`YOUTUBE_PER_VIEW`). An
  upload per 3,000 views (YouTube reported 4 billion views and 60 hours
  uploaded a day in 2012, at a few minutes a video); 0.03 ratings and
  0.0034 comments per view (likes and dislikes, and comments, over all
  views of the 6,348 videos in Kaggle's "Trending YouTube Video
  Statistics", US, Nov 2017 to Jun 2018); and subscriptions and sign-ups
  per view, assumptions with no public source. How much a viewer watches
  and browses per view has no public source either, so heartbeats, `watch`
  and `browse` keep the measured mix's proportions to each other. It picks
  videos by popularity (`POPULARITY=zipf`, below). Uploads and sign-ups are then too
  rare to start one a minute, so their rates are set per hour.
- **`hot`**: one scenario, `HOT`, made the obvious hot path with `HOT_SHARE`
  of all requests, the others sharing the rest in the measured mix's
  proportions. `HOT=heartbeats` (the default) puts it on playback: in the
  micro-services build one service, in the monolith every replica. hot-1
  ran this, the playback-heartbeat case only.
- **`service`**: one service, `HOT`, made the hot path with `HOT_SHARE` of
  all requests, through the `service` scenario (`scenarios/service.js`),
  the rest the `youtube` mix as background. Each service's iteration is a
  fixed set of requests to the routes the gateway sends to it
  (`internal/gateway/routes.gen.go`), as a client of that part of the site
  makes them: logins (Argon2id), refreshes and the key set for `auth`;
  profiles, channel pages and handles for `users`; lists, video pages,
  thumbnails and captions for `video`; a whole playback session for
  `playback`; posting, reading and liking for `comments`; ratings, counts
  and subscriptions for `engagement`; the four feeds for `feed`;
  suggestions and searches for `search`; a playlist, Watch Later and liked
  videos for `playlists`; the inbox, its badge and bells for
  `notifications`; beacons and a creator's own figures for `analytics`.
  Three have no hot path of their own: `recommendations` serves viewers
  only through `feed`, `transcode` only through uploads (at 200 req/s far
  more transcodes than the lab can run), and every request crosses the
  gateway. The routes that `LATENCY` (`profiles.js`) leaves without a
  budget get one in this mix only (`SERVICE_LATENCY`), so each service is
  judged on its own routes and the other mixes' verdicts stay as they were.
  The analysis counts each level's requests by the service they are routed
  to (`level_services.csv`), and a run whose hot service took less than 85%
  of a level is invalid. Each level also gets its collateral damage, to show
  how well the other services are isolated from the hot one: the budgets
  missed on other services' routes, kept apart from the hot service's own,
  the other route nearest its budget or furthest past it, those routes'
  failures, and whether the busiest host reached 90% CPU, where the lab
  rather than the build ran out. And how long the hot component (the
  monolith, or the service) ran at its HPA's most replicas, where the
  ceiling both builds share ran out (`components.csv` gives every
  component's). The cluster's Prometheus keeps 15 days or 17 GB, so a
  campaign exported again later can read these from a file saved while it
  ran (`HPA_MAX_FILE`).

`POPULARITY` decides which videos `watch`, `heartbeats` and `engage` pick:
`uniform`, every video alike, or `zipf`, the video at popularity rank k with
weight 1/k^`ZIPF_EXPONENT`, as views on YouTube fall off with rank (Cha et
al., IMC 2007). The default, 0.8, lies within what YouTube studies report:
0.56 for the requests on one campus (Gill, "YouTube Workload
Characterization", MSc thesis, Calgary, 2008), about 0.84 for the Kaggle
trending videos ranked 10 to 1,000, 1.0 in Cha et al.'s own simulation, and
0.67 to 2 from the view-count exponents they fitted (1.5 to 2.5). The ranks
are a seeded shuffle of the catalogue, so the same videos are popular in both
builds. Over the seeded 1,000 videos at
0.8, the top 10 take about 23% of views and the top 100 about 53%.
`browse` picks from what the feeds and listings return, as before.

The series for each (the thesis's test plan: `Report.nosync`,
`test-plan-mixes.md`):

```sh
# The youtube mix, the same levels and order as thesis-2.
BASE_URL=https://streamy.example/api ./series.sh thesis-3 \
  -e LEVELS=40,80,120,160,200,240,280,320 -e MIX=youtube

# A hot path: three runs per build at 200 req/s, 5 minutes of warm-up and
# 10 measured.
BASE_URL=https://streamy.example/api ORDER="m s s m m s" ./series.sh hot-1 \
  -e LEVELS=200 -e LEVEL_HOLD=15m -e MIX=hot -e HOT=heartbeats

# First, calibration: per service, one run per build climbing 200 to 600
# req/s, 2 minutes of warm-up and 4 measured a level, each run ended once a
# level fails or drops over 5%. Not thesis data: it shows where each build
# scales out and where the lab runs out, to choose the campaign's level.
BASE_URL=https://streamy.example/api KEY_ROTATIONS="06:27 18:27" CALIBRATE=1 \
  REFERENCE=results/thesis-2.reference.json ./services.sh cal-1
python3 analysis/calibration.py out/cal-1

# Every service made the hot path in turn: per service, three runs per
# build at 200 req/s, 5 minutes of warm-up and 20 measured, waiting out the
# signing keys' rotations; then the campaign in one table.
BASE_URL=https://streamy.example/api KEY_ROTATIONS="06:27 18:27" ./services.sh hot-2
python3 analysis/hot_services.py out/hot-2
```

`services.sh` runs one series per service (`hot-2-auth`, runs
`hot-2-auth-monolith-1` and so on), all from one reference start data,
and exports each to `out/hot-2/SERVICE` when it ends. `SERVICES` sets which
and in what order, and `REFERENCE` an earlier campaign's start data to
check against (`results/thesis-2.reference.json`, as hot-1 and thesis-3
did). A run takes about 55 minutes with its preparation, so the eleven
services' 66 runs take about 60 hours. A rerun added to a service later is
exported by hand, with `export_runs.py` and every run ID of that service.
`LEVELS` takes several rates, each ramped to over `RAMP` and held for
`HOLD`, so the campaign can run at the level calibration chose, or at more
than one.

Calibration (`CALIBRATE=1`) changes the defaults to `ORDER="m s"`,
`LEVELS=200,300,400,500,600`, `RAMP=2m`, `HOLD=6m`, `WARMUP=2m` and
`STOP_AT=0.05`. A run takes about 70 minutes with its preparation, less
when it stops early, so the eleven services' 22 runs take up to about 26
hours. `calibration.py` writes `calibration.csv`, per service, build and
level: the rate achieved, failures, drops, the hot service's p95 and p99
and budgets; the hot component's pods and CPU used against requested (the
monolith, or the service), the gateway's pods, the cost, the busiest host
and the workers' steal, and the collateral damage. `calibration_summary.csv`
gives, per service and build, the level the hot component scaled out at,
the highest level within every budget, and where the lab saturated (a host
at 90% CPU or more).

## Settings

All are environment variables (`k6 run -e NAME=value`, or `env:` in the
in-cluster chart).

| Variable                    | Default                  | Meaning                                                             |
| --------------------------- | ------------------------ | ------------------------------------------------------------------- |
| `BASE_URL`                  | `http://localhost:8080`  | The API                                                             |
| `PROFILE`                   | `smoke`                  | `smoke`, `load`, `stress`                                           |
| `SCENARIOS`                 | all                      | Comma separated subset                                              |
| `VUS`                       | 50                       | Peak VUs across the VU-based scenarios (load; stress multiplies it) |
| `DURATION`, `RAMP`          | `10m`, `2m`              | Hold and ramp time per stage                                        |
| `HEARTBEAT_RATE`            | 200                      | Heartbeats per second in `heartbeats`                               |
| `LEVELS`                    | `40,80,120,160,200,240`  | Total requests per second at each level (levels)                    |
| `LEVEL_RAMP`, `LEVEL_HOLD`  | `3m`, `15m`              | Ramp to and hold of each level                                      |
| `WARMUP`                    | `5m`                     | Start of each hold that analysis leaves out                         |
| `STOP_AT`                   | `0`                      | End a levels run once a level fails, or the run drops, this share of a hold's load (0: never) |
| `MAX_VUS_FACTOR`            | 20                       | Times its at-rest length an iteration may take before k6 drops one  |
| `MIX`                       | `measured`               | What a level's requests are made of: `measured`, `youtube`, `hot`, `service` (Mixes) |
| `HOT`, `HOT_SHARE`          | `heartbeats` (`MIX=hot`), 0.9 | The scenario (`MIX=hot`) or service (`MIX=service`) made the hot path, and its share of all requests |
| `POPULARITY`                | `uniform` (`zipf` with `MIX=youtube` or `service`) | How viewers pick videos to watch, rate and comment on (Mixes) |
| `ZIPF_EXPONENT`             | 0.8                      | `POPULARITY=zipf`: how steeply views fall off with a video's rank   |
| `LOG_FAILURES`              | unset                    | Set to 1 to log every failed check with its status and body (series.sh does for seeds) |
| `WATCH_SECONDS`             | 12 (smoke), 120          | How long a `watch` viewer watches                                   |
| `HEARTBEAT_INTERVAL`        | server's suggestion      | Seconds between a viewer's heartbeats                               |
| `THINK_TIME`                | 0.2 (smoke), 1           | Mean pause between actions; 0 for raw throughput                    |
| `USERNAME`, `PASSWORD`      | unset                    | One existing account for every VU, instead of the seeded ones       |
| `SEED_USERS`, `SEED_PREFIX`, `SEED_PASSWORD` | 200, `seed`, `streamy-seed-password` | The seeded accounts VUs log in as  |
| `SEED_VIDEOS_PER_USER`, `SEED_CONCURRENCY`, `SEED_PUBLISH_WAIT` | 5, 4, 120 | seed.js only                      |
| `SEED_PHASE`, `SEED_SUBSCRIPTIONS`, `SEED_RATINGS`, `SEED_COMMENTS` | `content`, 5, 10, 5 | seed.js only: which phase, and each account's engagement |
| `STORAGE_ENDPOINT_OVERRIDE` | unset                    | Send presigned requests here, keeping the signed `Host` header      |
| `UPLOAD_FILE`               | `fixtures/sample.mp4`    | The file uploaded (path relative to `lib/`)                         |
| `ARCHITECTURE`, `RUN_ID`    | `monolith`, empty        | Tags on every metric, to group and separate runs                    |

### Presigned URLs from inside the cluster

Upload parts and HLS manifests go to presigned object-store URLs, signed for
the store's public endpoint (`storage.publicEndpoint` in the chart:
`localhost:9000` on kind). That works from the host. Inside the cluster
`localhost` is the k6 pod, so `STORAGE_ENDPOINT_OVERRIDE` (set by the
in-cluster chart to the Garage Service) makes `lib/storage.js` send each
presigned request there with `Host: localhost:9000`, which is what the
signature covers. Garage accepts it; without the Host header it refuses it.

## Running

Commands assume the kind setup in `deploy/README.md` (API on
`localhost:8080`); run them through devbox, which pins k6.

```sh
# Seed: 200 accounts with a channel and 5 published videos each, then their
# subscriptions, ratings and comments.
devbox run -- just seed

# Smoke, from the host.
devbox run -- just loadtest smoke

# A load run of watch and heartbeats only.
devbox run -- k6 run -e PROFILE=load -e SCENARIOS=watch,heartbeats \
  -e VUS=100 -e HEARTBEAT_RATE=500 -e DURATION=15m -e RUN_ID=m-watch-1 loadtest/main.js
```

In the cluster, results go to the Job log and, over remote write, to the
release's Prometheus (`k6_*` series, labelled with `name`, `scenario`,
`profile`, `architecture` and `run_id`):

```sh
devbox run -- just loadtest-cluster smoke                  # PROFILE=smoke
devbox run -- just loadtest-cluster load main.js \
  --set env.VUS=200 --set env.HEARTBEAT_RATE=1000 --set env.RUN_ID=m-load-1
devbox run -- just loadtest-cluster smoke seed.js          # seed in-cluster
```

k6 exits non-zero when a threshold is crossed, so the Job is marked Failed:
that is the run's verdict, not a crash. Read the summary with
`kubectl -n streamy logs job/<name>`.

## Analysis

`analysis/export_runs.py` turns recorded runs (`run.sh`) into CSV tables for
the thesis, from what k6 saved and from Prometheus (the release's, for k6's
request counts and Garage's S3 requests, and the cluster's, for pods, CPU,
memory, network, volumes and the Gateway's Envoy). For a levels run,
`levels.csv` has a row per level's steady state: the rate served, errors,
the heartbeat's latency, whether every budget in `profiles.js` was met (and
which were not), the pods, CPU and memory the system under test requested
and used, and what it would cost an hour on AWS, in total (`Cost (USD/h)`)
and by kind of charge. `components.csv` breaks the same bill down by
component: the monolith, or each service and the gateway, and the stores.

Transcoding outlives the run: an upload in the last minutes is still being
encoded when k6 stops, and a backlog built at the top levels takes longer.
`data.py settle` waits until no transcode job is unfinished, and the end
snapshot records when each was queued and finished. From it, `runs.csv`
gives the jobs unfinished when the run ended, how long after the end the
last one finished (`Transcode drain (s)`), what that time cost (`Transcode
drain cost (USD)`: the bill below, for the system under test as it ran
then, with no load) and the CPU transcoding used (`Transcoding CPU in drain
(core-s)`). `levels.csv` gives each level's transcode time, queued to
completed, at p50 and p95: how far behind transcoding fell at that rate.

The drain's cost is in the levels' bills: a level is not served until its
uploads are transcoded. It is shared out by the jobs each level left
unfinished at the run's end (`Transcodes left at end`; a job queued in a
ramp belongs to the level it ramps to), and each share is spread over its
level's steady window, as `Transcode drain (USD/h)` in `Cost (USD/h)`.
`Transcode drain share (USD)` is the share itself, so the cost without it
can be had back.
Observability, the frontend and one-off jobs are not the system under test
(`SUT_EXCLUDE`).

#### The bill

What AWS would charge to run the system under test as deployed, every
charge that changes with the build or the load, at us-east-1 on-demand list
prices (the `PRICE_*` settings; check them, and cite the date, when
reporting):

| Charge             | As                    | Measured from                                                         |
| ------------------ | --------------------- | --------------------------------------------------------------------- |
| Compute            | EKS on Fargate        | Each running pod's requests, plus 256 MiB, rounded up to the smallest Fargate size that holds them; per vCPU-hour and GB-hour |
| Volumes            | EBS gp3, EFS          | Each claim a running pod mounts, at its provisioned size; ReadWriteMany claims (`RWX_CLASSES`) as EFS |
| Object storage     | S3 Standard           | Garage's bytes (between `data.py`'s snapshots) per GB-month, and its requests by operation per thousand; Garage's pod and volume are not billed |
| Cross-zone traffic | Data transfer         | Bytes each pod received (cAdvisor), less what came from the Gateway (Envoy's bytes to that backend) and from the object store (free within a region); `(ZONES - 1) / ZONES` of it, charged in and out |
| Load balancer      | ALB                   | An hour, plus LCUs: the larger of new connections/25 and GB processed an hour, from k6's bytes and the requests that had to connect |
| Internet egress    | Data transfer out     | What k6 received                                                     |
| Control plane      | EKS                   | An hour                                                              |
| Transcode drain    | All of the above      | The level's share of the bill while transcoding finished after the run (above) |

Three zones, one per worker, as the pods are spread here, with no
zone-aware routing: two bytes in three between pods cross a zone. Traffic is
charged to the component that receives it; what the object store sends is
taken from the first of `STORE_READERS` the build runs (transcode, or the
monolith). Telemetry is left out with observability: it is received by the
collector, which is not the system under test.

Every input to the bill is also exported unpriced, in `raw/`: each pod's
requests every 30 s, each pod's network bytes, the volumes, the Gateway's
bytes per backend, S3 requests by operation, k6's bytes and new connections
per level, and the prices and rules used (`raw/prices.csv`). A bill under
other rules, without Fargate's rounding, say, or with other prices, can be
recalculated from them.

`Cost at requests (USD/h)` keeps the earlier, simpler measure (requested
vCPU and GiB at Fargate's prices, no rounding and nothing else), to compare
with runs exported before the bill.

`Cost without Fargate sizing (USD/h)` is the whole bill with each pod's
compute at what it requested, at the same prices, but without Fargate's
256 MiB overhead, its smallest size (0.25 vCPU, 0.5 GB) and its rounding
up. Those weigh most on many small pods, so the gap between the two bills
is what the pricing model, rather than the architecture, costs a build.
`components.csv` gives both per component, `pooled_levels.csv` both across
runs, and `hot_services.py` the micro-services build's cost over the
monolith's on each.

`analysis/crossover.py` reads the levels tables of both builds and, per
build, fits `cost = fixed + marginal x rate` over the shared range: the
levels at which every build met every budget. Fitted over its own levels
instead, a build that holds its budgets further would have its line bent by
levels the other never reached, and the lines could cross where nothing was
compared. `fits.csv` still gives each build's highest level meeting its
budgets. The builds cost the same at

    rate* = (fixed_b - fixed_a) / (marginal_a - marginal_b)

below which the build with the smaller fixed cost is cheaper, and above which
the one with the smaller marginal cost. It says whether `rate*` lies inside the
measured range or is extrapolated, and `compare.csv` sets the measured levels
side by side, since the autoscaler adds whole pods and real cost is a
staircase around the line.

```sh
# On the load generator, one run per build.
BASE_URL=https://api.example ./run.sh monolith-levels-1 -e PROFILE=levels
BASE_URL=https://api.example ./run.sh services-levels-1 -e PROFILE=levels -e ARCHITECTURE=microservices

# Then, with the results copied back and kubectl pointing at the cluster:
python3 analysis/export_runs.py results out/monolith monolith-levels-1
python3 analysis/export_runs.py results out/services services-levels-1
python3 analysis/crossover.py out out/monolith/levels.csv out/services/levels.csv

python3 -m unittest discover -s analysis    # the analysis's own tests
```

For a series (A series, above), export every run of both builds at once,
with the series' reference (`REFERENCE_SNAPSHOT`), without which no run's
start data is checked. Each gets a verdict in `validity.csv`; an invalid
run is run again, not left out. Over each build's valid runs, `pooled_levels.csv` judges every
level on all their steady requests pooled, and gives the median and
quartiles across runs of cost, CPU and the rate achieved;
`pooled_endpoints.csv` does the same per endpoint. `crossover.py --pooled`
then fits each build's line through its levels' medians, over the levels
at which every build met every budget pooled, and bootstraps whole runs for
a 95% interval on the crossover:

```sh
REFERENCE_SNAPSHOT=results/thesis-1.reference.json \
  python3 analysis/export_runs.py results out/thesis-1 $(cd results && ls thesis-1-*.args | sed 's/\.args$//')
python3 analysis/crossover.py out/thesis-1 out/thesis-1/levels.csv --pooled out/thesis-1/pooled_levels.csv
```

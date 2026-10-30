# Deploying Streamy

| Path                      | What                                                                    |
| ------------------------- | ----------------------------------------------------------------------- |
| `Containerfile`           | Per-module service images (`--build-arg MODULE=<module>`), distroless   |
| `monolith/Containerfile`  | The monolith image: debian-slim with ffmpeg/ffprobe, non-root           |
| `helm/streamy`            | The chart: monolith, PostgreSQL, Garage, key replacer, collector, Prometheus ([README](helm/streamy/README.md)) |
| `helm/streamy-loadtest`   | Runs `loadtest/` as a k6 Job in the cluster                             |
| `kind/`                   | A local cluster: config, values, `up.sh`, `down.sh`                     |
| `postgres/`               | The database init script, shared by Compose and the chart               |

The load tests themselves are in [`loadtest/`](../loadtest/README.md).

Every tool (kind, kubectl, helm, k6, kubeconform, just) is pinned in
`devbox.json`; run commands through `devbox run --` or inside `devbox shell`.
Docker must be running.

## Bring it up on kind

```sh
devbox run -- just kind-up          # same as: devbox run -- deploy/kind/up.sh
```

This creates the `streamy` kind cluster from `kind/cluster.yaml` (once),
builds `streamy-monolith` and `streamy-key-replacer` tagged by commit, loads
them into kind, and runs `helm upgrade --install streamy` into the `streamy`
namespace with `kind/values.yaml`, waiting for every pod and hook Job. Re-run
it after a code change: it rebuilds under a new tag and rolls the pods.

While `go.mod` replaces go-api-gen with a local checkout
(`../../go-api-gen/date-params`), the builds pass that directory as the
`go-api-gen` build context; set `GO_API_GEN_CONTEXT` to point elsewhere. Once
the replace is gone nothing needs to change: the Containerfiles fall back to an
empty context.

The kind config maps these to the host:

| Service                 | Address                 |
| ----------------------- | ----------------------- |
| API                     | http://localhost:8080   |
| S3 (Garage)             | http://localhost:9000   |
| Public images (Garage)  | http://localhost:9002   |
| Prometheus              | http://localhost:9090   |

```sh
curl -i http://localhost:8080/healthz                        # 204
curl -i http://localhost:8080/readyz                         # 204 once the database answers
curl -s http://localhost:8080/auth/.well-known/jwks.json     # the signing keys
kubectl --context kind-streamy -n streamy get pods
```

On a cluster without the port mappings, port-forward instead; presigned URLs
name `localhost:9000` and image links `localhost:9002`, so forward Garage's S3
and website ports to those:

```sh
kubectl -n streamy port-forward svc/streamy-monolith 8080:8080 &
kubectl -n streamy port-forward svc/streamy-garage 9000:3900 9002:3902 &
kubectl -n streamy port-forward svc/streamy-prometheus 9090:9090 &
```

Useful `up.sh` settings: `SKIP_BUILD=1 IMAGE_TAG=<tag>` redeploys images
already loaded, `BUILD_ONLY=monolith` rebuilds one image, and anything after the
script name is passed to `helm upgrade`, e.g. `--set monolith.replicaCount=3`.

## Run the load tests

```sh
# 1. Seed accounts, channels and videos (20 x 3 by default).
devbox run -- just seed

# 2. Smoke: every scenario once, from the host.
devbox run -- just loadtest smoke

# 3. Load, from inside the cluster, streaming results to Prometheus.
devbox run -- just loadtest-cluster load main.js \
  --set env.VUS=100 --set env.HEARTBEAT_RATE=500 --set env.DURATION=10m \
  --set env.RUN_ID=monolith-load-1
```

Then query Prometheus at http://localhost:9090, e.g. the heartbeat p95 as k6
saw it and the request rate the monolith reported:

```promql
k6_http_req_duration_p95{name="POST /playback/sessions/{id}/heartbeat", run_id="monolith-load-1"}
sum by (streamy_architecture) (rate(http_server_request_duration_seconds_count[1m]))
```

A stress run is the same with `stress` as the profile. See
[`loadtest/README.md`](../loadtest/README.md) for every scenario and setting.

## Tear down

```sh
devbox run -- just kind-down              # uninstall; keeps data and credentials
devbox run -- just kind-down --purge      # also delete the namespace and its volumes
devbox run -- just kind-down --cluster    # delete the kind cluster
```

## Checks

```sh
devbox run -- just helm-check   # helm lint + kubeconform -strict on both charts
```

default:
    just --list

# Start compose stack
[group("Compose")]
compose-start:
    docker compose up -d

# Stop compose stack
[group("Compose")]
compose-stop:
    docker compose --profile microservices down --remove-orphans

# Build and start the micro-services build: every service, NATS, Garage, the collector and the gateway on :8080
[group("Compose")]
compose-microservices:
    docker compose --profile microservices up -d --build

# Build key replacer image
[group("Docker")]
build-key-replacer:
    docker build \
      --build-arg="MODULE=key-replacer" \
      -f deploy/Containerfile \
      -t streamy_key-replacer \
      .

# Run key replacer image
[group("Docker")]
run-key-replacer: build-key-replacer
    docker run -it --rm streamy_key-replacer


# Run the test suite
[group("Go")]
test:
    go test ./...

# Run the blob tests against a throwaway Garage, as CI does
[group("Go")]
test-s3:
    #!/usr/bin/env bash
    set -euo pipefail
    trap 'deploy/garage/dev.sh stop' EXIT
    eval "$(deploy/garage/dev.sh start)"
    go test -count=1 ./pkg/blob/

# Vet and lint all Go code
[group("Go")]
lint:
    go vet ./...
    golangci-lint run

# Regenerate every module's API, the shared schemas, the unified spec, and the gateway's routes
[group("Codegen")]
gen-api:
    go tool go-api-gen build
    go tool go-api-gen unify
    go run ./internal/tools/genroutes

# Fail if the generated API code, bundled specs or unified spec are out of date
[group("Codegen")]
check-api:
    go tool go-api-gen check
    go tool go-api-gen unify --stdout | diff -u docs/api/openapi.yaml -

# Lint the module contracts, then regenerate their Go code with buf
[group("Codegen")]
gen-contracts:
    buf lint
    buf generate
    go run ./internal/tools/genports pkg/contracts

# Generate a new migration for a module from its schema
[group("Migrations")]
migrate-diff module name:
    ./scripts/migrations.sh diff {{module}} {{name}}

# Apply pending migrations to a module's own database, as its service does
[group("Migrations")]
migrate module="auth":
    go run ./cmd/{{module}} migrate

# Build one service of the micro-services build, or the gateway
[group("Docker")]
build-service module tag="dev":
    docker build \
      -f deploy/service/Containerfile \
      --build-arg="MODULE={{module}}" \
      --build-arg="FFMPEG={{ if module == "transcode" { "yes" } else { "no" } }}" \
      -t streamy-{{module}}:{{tag}} \
      .

# Build the monolith image: every module, plus ffmpeg for transcode
[group("Docker")]
build-monolith tag="dev":
    docker build \
      -f deploy/monolith/Containerfile \
      -t streamy-monolith:{{tag}} \
      .

# Create the kind cluster if needed, build and load the images, and install the chart (MODE=microservices for that build)
[group("Kubernetes")]
kind-up *helm_args:
    ./deploy/kind/up.sh {{helm_args}}

# Uninstall the release; --cluster deletes the kind cluster, --purge the data too
[group("Kubernetes")]
kind-down *flags:
    ./deploy/kind/down.sh {{flags}}

# Lint the charts and validate their rendered manifests against the Kubernetes schemas
[group("Kubernetes")]
helm-check:
    helm lint deploy/helm/streamy deploy/helm/streamy-loadtest
    helm template streamy deploy/helm/streamy | kubeconform -strict -summary
    helm template streamy deploy/helm/streamy -f deploy/kind/values.yaml | kubeconform -strict -summary
    helm template streamy deploy/helm/streamy --set mode=microservices | kubeconform -strict -summary
    helm template streamy deploy/helm/streamy -f deploy/kind/values.yaml --set mode=microservices | kubeconform -strict -summary
    helm template streamy-loadtest deploy/helm/streamy-loadtest | kubeconform -strict -summary

# Seed accounts, channels, videos and their engagement for the scenarios (from the host)
[group("Load testing")]
seed users="200" videos="5" base_url="http://localhost:8080":
    k6 run -e BASE_URL={{base_url}} -e SEED_PHASE=content -e SEED_USERS={{users}} -e SEED_VIDEOS_PER_USER={{videos}} loadtest/seed.js
    k6 run -e BASE_URL={{base_url}} -e SEED_PHASE=engagement -e SEED_USERS={{users}} -e SEED_VIDEOS_PER_USER={{videos}} loadtest/seed.js

# Run k6 from the host: profile is smoke, load or stress; scenarios is a comma separated subset
[group("Load testing")]
loadtest profile="smoke" scenarios="" base_url="http://localhost:8080" *k6_args:
    k6 run -e BASE_URL={{base_url}} -e PROFILE={{profile}} -e SCENARIOS={{scenarios}} {{k6_args}} loadtest/main.js

# Run k6 inside the cluster as a Job, results to the log and Prometheus
[group("Load testing")]
loadtest-cluster profile="smoke" script="main.js" *helm_args:
    helm upgrade --install streamy-loadtest deploy/helm/streamy-loadtest \
      --kube-context kind-streamy --namespace streamy \
      --set profile={{profile}} --set script={{script}} {{helm_args}}
    kubectl --context kind-streamy -n streamy wait --for=create \
      job -l app.kubernetes.io/instance=streamy-loadtest --timeout=30s
    kubectl --context kind-streamy -n streamy logs -f \
      "job/$(kubectl --context kind-streamy -n streamy get job -l app.kubernetes.io/instance=streamy-loadtest --sort-by=.metadata.creationTimestamp -o name | tail -1 | cut -d/ -f2)"

# Generate an initial signing key so the auth service can start
[group("Auth")]
generate-key:
    go run ./cmd/key-replacer -once

# Walk the creator and viewer paths against a running monolith: register,
# upload, transcode, publish, play, heartbeat, hide
[group("Load testing")]
smoke base_url="http://localhost:8080":
    python3 scripts/smoke.py {{base_url}} loadtest/fixtures/sample.mp4

# Write CHANGELOG.md with the commits since the last tag as release `tag` (e.g. v1.0.0), as the Release workflow does
[group("Release")]
changelog tag:
    git cliff --config cliff.toml --tag {{tag}} --output CHANGELOG.md

# Build a tag's release notes and files into `dir`, as the release workflow does
[group("Release")]
release-assets tag dir="dist":
    scripts/release.sh assets {{tag}} {{dir}}

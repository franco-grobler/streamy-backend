default:
    just --list

# Start compose stack
[group("Compose")]
compose-start:
    docker compose up -d

# Stop compose stack
[group("Compose")]
compose-stop:
    docker compose down --remove-orphans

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

# Vet and lint all Go code
[group("Go")]
lint:
    go vet ./...
    golangci-lint run

# Regenerate the OpenAPI bundle and server code for a module
[group("Codegen")]
gen-api module="auth":
    ./scripts/gen-api-docs.sh {{module}}

# Generate a new migration for a module from its schema
[group("Migrations")]
migrate-diff module name:
    ./scripts/migrations.sh diff {{module}} {{name}}

# Apply pending migrations for a module
[group("Migrations")]
migrate module="auth":
    go run ./cmd/{{module}}/migrator

# Report the migrations that would be applied, without applying them
[group("Migrations")]
migrate-dry-run module="auth":
    go run ./cmd/{{module}}/migrator -dry-run

# Build the auth service image
[group("Docker")]
build-auth:
    docker build \
      --build-arg="MODULE=auth" \
      -f deploy/Containerfile \
      -t streamy_auth \
      .

# Generate an initial signing key so the auth service can start
[group("Auth")]
generate-key:
    go run ./cmd/key-replacer -once

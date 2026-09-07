---
Status: Draft
Version: 1.0.0
Owner: Franco Grobler
Last Updated: 2026-09-05
---

# Go modernisation

<!--toc:start-->

- [Go modernisation](#go-modernisation)
  - [Introduction](#introduction)
  - [Toolchain](#toolchain)
  - [Step 1 — `go fix`](#step-1--go-fix)
  - [Step 2 — the standard library `uuid` package](#step-2--the-standard-library-uuid-package)
  - [Step 3 — the deprecated `crypto/ecdsa` fields](#step-3--the-deprecated-cryptoecdsa-fields)
  - [Rebuilding golangci-lint](#rebuilding-golangci-lint)
  - [Step 4 — UUIDv7 identifiers](#step-4--uuidv7-identifiers)
  - [Step 5 — the shared identifier base](#step-5--the-shared-identifier-base)
  - [Deliberately not done](#deliberately-not-done)
  - [Verification](#verification)
  - [Repeating this](#repeating-this)
  <!--toc:end-->

## Introduction

The repository moved from Go 1.25 to 1.27.1. This document records what that
made possible, what it made necessary, and how each change was checked.

"Modernisation" here covers three separate things, which are worth keeping apart
because they are found by different tools and carry different risk:

1. **Rewrites the toolchain can prove.** `go fix` applies these mechanically.
2. **A dependency the standard library absorbed.** `github.com/google/uuid`
   became `uuid`. Mostly a drop-in, with one sharp edge at the database
   boundary.
3. **APIs deprecated by a newer Go than the module previously targeted.** These
   were already deprecated upstream but invisible here, because the deprecation
   post-dated the module's own `go` directive.

Steps 4 and 5 are a fourth kind: not modernisations at all, but design changes
that the second one made cheap, since the standard library package is what put
v7 within reach without a dependency. They are recorded here because they are
only reachable from it.

The work landed as one commit per step:

| Commit    | Step                                        |
| --------- | ------------------------------------------- |
| `c293ffb` | `go fix`: promoted field initialisation     |
| `3926774` | standard library `uuid`                     |
| `6bec6b9` | golangci-lint rebuilt against the pinned Go |
| `ff453ab` | deprecated `crypto/ecdsa` fields            |
| `dbc2d2c` | Atlas dev database scoped to every schema   |
| `0677a38` | `auth.users` keyed on a UUIDv7              |
| `da55f18` | identifier base in the shared contract      |

## Toolchain

`go.work` and all three `go.mod` files name `go 1.27.1`, the patch release
rather than the minor. nixpkgs only carries 1.27.0, so `nix/flake.nix` takes the
nixpkgs Go derivation and swaps in the 1.27.1 source tarball; `devbox.json`
consumes it as `path:./nix#go`.

The `path:` prefix matters. A bare `./nix#go` is read as `git+file:` and fails
on files that are not yet committed:

```text
error: Path 'nix/flake.nix' in the repository … is not tracked by Git.
```

Pinning the patch release in the `go` directive is what makes the flake
necessary. Had the directive said `1.27`, the nixpkgs 1.27.0 build would have
satisfied it directly. With `1.27.1`, anything older triggers a toolchain
download at build time under the default `GOTOOLCHAIN=auto`, so the flake
supplies a Go that already is 1.27.1 and no download happens.

## Step 1 — `go fix`

In Go 1.27 `go fix` is the modernizer driver rather than the old API rewriter.
It registers 26 analysers and **runs all of them by default**:

```text
any            atomictypes    buildtag       embedlit       errorsastype
forvar         hostport       inline         mapsloop       minmax
newexpr        omitzero       plusbuild      rangeint       reflecttypefor
slicesbackward slicescontains slicessort     stditerators   stringsbuilder
stringscut     stringscutprefix stringsseq   testingcontext unsafefuncs
waitgroupgo
```

Run across all three modules, the whole set reported exactly one opportunity.
The codebase was already using `any`, range-over-int, the `slices` and `maps`
helpers, and `strings.Cut` where they applied.

The one finding was `embedlit`, in `pkg/jwt/creation.go`. Go 1.27 allows a
composite literal to set fields promoted from an embedded struct, so the nested
literal is no longer needed to reach them:

```go
// before
claims := &Claims{
    Method: method,
    Type:   tokenType,
    RegisteredClaims: jwt.RegisteredClaims{
        Subject: subject,
        Issuer:  issuer,
        // …
    },
}

// after
claims := &Claims{
    Method:  method,
    Type:    tokenType,
    Subject: subject,
    Issuer:  issuer,
    // …
}
```

This is a language feature, not a library one, so the rewritten file only
compiles under a `go` directive of 1.27 or later.

`go fix -diff` prints the patch instead of applying it and **exits non-zero when
the diff is not empty**, which makes it usable as a CI check.

## Step 2 — the standard library `uuid` package

Go 1.27 added `uuid`, implementing RFC 9562. It covers everything this
repository asked of `github.com/google/uuid`.

Generation is unchanged in substance: `uuid.New` is documented as equivalent to
`NewV4` in the standard library, and `google/uuid`'s `New` was also v4, so
identifiers kept the same version and shape through that step. They did not stay
v4: see [step 4](#step-4--uuidv7-identifiers).

Two differences are cosmetic:

| `github.com/google/uuid` | `uuid`                    |
| ------------------------ | ------------------------- |
| `uuid.NewString()`       | `uuid.New().String()`     |
| `uuid.Nil` (a variable)  | `uuid.Nil()` (a function) |

The third is not.

### The `database/sql` gap

`google/uuid`'s `UUID` implements `driver.Valuer` and `sql.Scanner`. The
standard library type deliberately implements only `String`, `MarshalText`,
`AppendText` and `UnmarshalText` — no database interfaces — and `database/sql`
has no fallback to the text encodings. Its underlying type is `[16]byte`, which
the default parameter converter does not accept.

This is worth stating plainly because of how it fails. `QueryRow` takes its
arguments as `any`, so:

```go
u.DB.QueryRow(query, user.UUID)
```

still **compiles** after the swap and fails at runtime instead. A build and a
unit-test run that does not touch a database will both stay green.

Both directions therefore go through the canonical text form, which is what
Postgres accepts for, and returns from, a `uuid` column:

- **Writing** — query arguments call `UUID.String()` at the call site.
- **Reading** — columns are scanned through `uuidColumn`, a small `sql.Scanner`
  adapter added in `internal/auth/services/uuid.go`. It accepts `string` or
  `[]byte`, since drivers differ on which they hand back, and maps `NULL` to the
  Nil UUID.

`github.com/google/uuid` remains in `go.mod` as an **indirect** dependency. No
first-party code imports it; it arrives through the OpenTelemetry SDK:

```text
$ go mod why github.com/google/uuid
github.com/franco-grobler/streamy-backend/pkg/telemetry
go.opentelemetry.io/otel/exporters/stdout/stdoutlog
go.opentelemetry.io/otel/sdk/resource
github.com/google/uuid
```

## Step 3 — the deprecated `crypto/ecdsa` fields

`crypto/ecdsa` deprecated `PublicKey.X`, `PublicKey.Y` and `PrivateKey.D` in Go
1.26, with replacements available since 1.25.

These had never been reported here. staticcheck raises a deprecation against the
**module's own Go version**, so under `go 1.25` a deprecation introduced in 1.26
is correctly silent. Raising the directive surfaced five occurrences at once —
an effect worth expecting on any minor-version bump.

`pkg/jwt/jwk.go` used the coordinates to build JWK members. `PublicKey.Bytes`
returns the uncompressed SEC 1 encoding — a `0x04` marker byte followed by the
two coordinates, each already padded to the curve's width — so the fixed width
that RFC 7518 §6.2.1.2 requires now falls out of slicing the point, where it
previously came from `big.Int.FillBytes`:

```go
func coordinates(publicKey *ecdsa.PublicKey) (string, string, error) {
    point, err := publicKey.Bytes()
    if err != nil {
        return "", "", fmt.Errorf("failed to encode the public key: %w", err)
    }

    size := (publicKey.Curve.Params().BitSize + 7) / 8

    return base64.RawURLEncoding.EncodeToString(point[1 : 1+size]),
        base64.RawURLEncoding.EncodeToString(point[1+size:]),
        nil
}
```

The embedded `Curve` field is not deprecated, so `curveName` and
`SigningMethodFor` are unaffected.

**Why this needed a golden check.** Key IDs are RFC 7638 thumbprints taken over
these coordinates. Any change to the encoding — a lost leading zero, a different
width — changes every `kid`, and tokens already in circulation carry the old one
in their header. Verification selects the key by `kid`, so a silent encoding
change would invalidate live tokens without failing a single existing test: the
suite generates a fresh random key per run and never asserts against a fixed
expected value.

The check was therefore done explicitly. A fixed P-521 point was encoded through
`NewJSONWebKey` before and after the refactor; `x`, `y` and `kid` were byte
identical.

`internal/key-replacer/keys_test.go` asserted on `PrivateKey.D` to show a real
private key had been loaded. It now calls `PrivateKey.Bytes`, which returns the
private scalar and errors on anything that is not a usable private key.

## Rebuilding golangci-lint

The version bump broke linting outright:

```text
can't load config: the Go language version (go1.25) used to build golangci-lint
is lower than the targeted Go version (1.27.1)
```

golangci-lint refuses to analyse a module newer than the toolchain it was built
with. The devbox registry build is compiled against 1.25, and even the current
nixpkgs `golangci-lint` (2.13.1) is compiled against 1.27.**0**, so neither can
lint a module pinned to 1.27.1.

It is now built in the flake against the same Go the flake exports. Its package
takes the Go builder as an argument, so the override goes through that rather
than through `buildGoModule`:

```nix
golangci-lint = pkgs.golangci-lint.override {
  buildGo127Module = pkgs.buildGo127Module.override { inherit go; };
};
```

`devbox.json` consumes it as `path:./nix#golangci-lint`, and
`golangci-lint version` now reports `built with go1.27.1`.

## Step 4 — UUIDv7 identifiers

This step is a design change rather than a modernisation, but it follows
directly from the previous one: the standard library package is what made v7
available without a dependency.

`auth.users` carries two identifiers, and both are now UUIDv7 generated by the
application:

| Column | Was                                   | Now                  |
| ------ | ------------------------------------- | -------------------- |
| `id`   | `bigint generated always as identity` | `uuid`               |
| `uuid` | `uuid`, generated v4                  | `uuid`, generated v7 |

`id` is the internal primary key. v7 leads with a 48 bit millisecond timestamp,
so generated keys still arrive in ascending order and the primary key index
keeps the insert locality the sequence gave it — the property that usually makes
random UUID keys a bad trade. Generating it in Go also means a row is fully
identified before it is written, with no round trip to learn its own key.

`uuid` is the public identifier that tokens carry as their subject. Moving it to
v7 as well keeps every identifier the service generates the same shape, and
**does mean an account's creation time can be read out of any issued token**.
That is a deliberate trade, not an oversight.

Three `uuid.New()` calls remain v4 on purpose. None of them is an identifier: a
dummy password hash used to equalise login timing, and two unique username
fragments in tests. Ordering buys them nothing and a timestamp is noise.

### Backfilling the existing rows

Postgres 18 provides `uuidv7()`. On 17 the migration assembles the value by
hand, in a `pg_temp` function that disappears with the session:

```sql
-- A 48 bit big-endian millisecond timestamp, then the trailing ten bytes of a
-- v4 UUID, which is where RFC 9562 puts the variant bits — so only the version
-- nibble has to be overwritten.
substring(int8send((extract(epoch from clock_timestamp()) * 1000)::bigint) from 3)
    || substring(uuid_send(gen_random_uuid()) from 7 for 10)
```

The identity property owns a sequence and has to be dropped before the type can
change, so the migration is two `alter table` statements rather than one.

### Two things to know

**The column is `NOT NULL` with no default.** An insert that does not supply an
`id` fails loudly rather than quietly taking a v4 from `gen_random_uuid()`. The
consequence is that the migration and the application code have to ship
together; the old code cannot write to the new column.

**The API-facing base was resolved separately**, in
[step 5](#step-5--the-shared-identifier-base).

### A prerequisite that had to be fixed first

`scripts/migrations.sh` set its Atlas dev URL to
`docker://postgres/17/dev?search_path=public`. Every table this repository
declares lives in its module's own schema, so Atlas was comparing two empty
copies of `public` and answering

```text
The migration directory is synced with the desired state, no changes to be made
```

to every question, including this one. `just migrate-diff` could not generate a
migration for any change at all. Dropping `search_path` fixed it.

Atlas then detected the change but could not express it: the community build
reports `unexpected attribute change (expect IDENTITY)` for a combined drop
identity and type change. The migration is hand-written, with `atlas.sum`
brought back in line by `scripts/migrations.sh hash auth`.

## Step 5 — the shared identifier base

Step 4 left `pkg/models` keyed on a UUID while `pkg/schemas` — the API-facing
side — still declared `ID uint64`, imported by nothing.

Both base types are now declared in `pkg/schemas/openapi.yaml` and generated
from it, so the shared base is part of the API contract rather than a Go type
sitting beside one:

```go
type Model struct {
    ID uuid.UUID `json:"id"`
}

type TimeStampedModel struct {
    CreatedAt time.Time  `json:"createdAt"`
    DeletedAt *time.Time `json:"deletedAt,omitempty"`
    ID        uuid.UUID  `json:"id"`
    UpdatedAt time.Time  `json:"updatedAt"`
}
```

### Which identifier `id` is

`id` on the wire is the **public `uuid` column**, not `auth.users.id`. The
primary key stays internal, as the comment in `schema.sql` says it should, and
clients get exactly one identifier to query by — the same value tokens already
carry as their subject.

This is worth stating because step 4 removed the reason the two columns were
originally split. When `id` was a sequence, "never expose the internal key" was
about not leaking row counts. Now that both are UUIDv7 the split is a weaker
distinction, and the choice of which one clients see is a decision rather than a
consequence.

### The x-go-type annotation is load-bearing

```yaml
id:
  type: string
  format: uuid
  x-go-name: ID
  x-go-type: uuid.UUID
  x-go-type-import:
    path: uuid
```

Without it, oapi-codegen maps `format: uuid` to `openapi_types.UUID`, which is
`github.com/google/uuid`. Regenerating without the annotation would therefore
undo [step 2](#step-2--the-standard-library-uuid-package) and reintroduce the
dependency as a direct one. `pkg/schemas/schemas_test.go` pins the wire form so
that this fails a test rather than passing silently.

### Two generation faults

Both were already recorded in `api-codegen.md`, and both had to be fixed before
any of the above could be generated at all.

1. **`skip-prune` was missing.** A spec that declares no operations has every
   component pruned as unused, which is why `schemas.gen.go` had held nothing
   but a package clause.
2. **Nothing ran `pkg/schemas/oapi-cfg.yaml`.** `gen-api-docs.sh` only ever
   invoked the per-module config. It now generates the shared package first,
   since anything referencing it needs it to exist.

A third surfaced while fixing them: the config set `output:`, which overrides
`-o` and resolves against the working directory, so generating from the
repository root dropped the file there instead of in `pkg/schemas`. The
per-module config does not set it; this one no longer does either.

Regenerating auth afterwards leaves `internal/auth/api/gen.go` and the published
bundle byte identical.

## Deliberately not done

- **`pkg/cache/main.go:5` —
  `exported type CacheSetOptions should have comment or be unexported`
  (revive).** Pre-existing, unrelated to the version bump, and a documentation
  decision rather than a mechanical one. It is the only outstanding lint
  finding.
- **Relaxing the `go` directive to `1.27`.** That would remove the need for both
  flake packages, at the cost of no longer pinning the patch release. The patch
  pin was kept.
- **Deduplicating `Authentication`, `TokenPair` and `Error`.** The shared spec
  and `internal/auth/api/openapi/components/schemas` both declare them, and they
  have drifted: auth's `Error` carries a `fields` map for validation messages
  that the shared one lacks, and its `Authentication.username` is constrained to
  1–150 characters where the shared one is a bare string. Auth's copies are the
  ones that reach the bundle and are enforced, so replacing them with the shared
  versions would be a behaviour change, not a tidy-up. Only the base was shared.
- **Wiring auth to the shared package with `import-mapping`.** Track A in
  `api-codegen.md` is still the right destination, but no auth schema references
  the base yet — nothing there returns a resource — so the config would be
  inert. It belongs with the first endpoint that needs it.
- **A `GET /auth/users/{id}` endpoint.** The base is ready for one, but adding
  it means an authorisation decision about who may read which user, which is out
  of scope here.

## Verification

Nothing below is quoted from documentation; each was run against this tree.

- `go build ./...`, `go vet ./...` and `gofmt -l` are clean across all three
  modules.
- `go test ./...` passes.
- **The UUID work was checked against a real database**, which is the only thing
  that exercises the `database/sql` gap described above. With Postgres 17 from
  `docker compose up -d db`, the migrations applied, and
  `STREAMY_TEST_DATABASE_DSN` set, the five `TestUserService*` integration tests
  pass — covering both writing the `uuid` column and reading it back. They were
  confirmed passing before the change as well, so the comparison is meaningful,
  and confirmed to have actually run rather than skipped.
- **The JWK encoding was compared before and after** on a fixed P-521 point, as
  described under step 3. Identical `x`, `y` and `kid`.
- `golangci-lint run ./...` reports only the one revive finding above; the five
  staticcheck deprecations are gone.
- **The UUIDv7 migration was applied to a real Postgres 17 instance** holding
  three seeded rows written under the old identity column. Each came out a
  distinct UUID with version nibble 7 and correct variant bits, in ascending
  order, and the primary key and its index survived.
  `scripts/migrations.sh diff auth` then reported the directory synced with the
  declared schema — which is a meaningful answer only because of the
  `search_path` fix above.
- The round trip test asserts the new key is non-nil, is version 7, and comes
  back from the database unchanged.
- `pkg/schemas/schemas_test.go` asserts that `id` reaches the wire as a plain
  UUID string and survives a round trip, and that an unset `deletedAt` is
  omitted.
- Running the full pipeline (`scripts/gen-api-docs.sh auth`) after the shared
  package changed leaves `internal/auth/api/gen.go` and
  `docs/api/auth/openapi.yaml` byte identical, so nothing downstream moved.

## Repeating this

After any future Go upgrade:

```sh
# 1. Mechanical rewrites. Run per module; the workspace root does not cover
#    cmd/monolith or cmd/key-replacer.
go fix -diff ./...            # review
go fix ./...                  # apply

# 2. Deprecations newly in scope for the raised go directive.
golangci-lint run ./...

# 3. The database round trip, which unit tests do not cover.
docker compose up -d db
STREAMY_TEST_DATABASE_DSN="postgres://streamy:streamy@localhost:15432/streamy_auth?sslmode=disable" \
    go test ./internal/auth/services/...
```

When the Go version changes, `nix/flake.nix` needs `goVersion` and the source
hash updated together. The hash comes from:

```sh
nix store prefetch-file https://go.dev/dl/go<goVersion>.src.tar.gz
```

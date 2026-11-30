# Streamy backend

<!--toc:start-->

- [Streamy backend](#streamy-backend)
  - [Introduction](#introduction)
  - [File structure](#file-structure)
  <!--toc:end-->

## Introduction

Streamy is basic video streaming platform developed to test the effect of
software architecture patterns on scaling. This forms part of the author's
Master's of Computer Science thesis. The thesis can be found [here](https://github.com/Franco-from-Owlish/msc-computer-science-thesis).

## File structure

The file system tree view is as follows:

```bash
.
├── cmd
│   ├── monolith       every module in one process
│   ├── <module>       one module as a service of its own
│   └── gateway        the micro-services build's API
├── deploy
├── go.mod
├── internal
├── LICENSE
├── pkg

```

| Folder   | Description                                                             |
| -------- | ----------------------------------------------------------------------- |
| cmd      | Entrypoint for each application                                         |
| deploy   | Containerfiles, Helm charts and a kind setup. See `deploy/README.md`.   |
| internal | Application specific logic.                                             |
| loadtest | k6 load tests, run from a host or in-cluster. See `loadtest/README.md`. |
| pkg      | Shared logic and general packages                                       |

## CI

`.forgejo/workflows/ci.yml` runs on every pull request and on pushes to `main`,
on the Forgejo instance's `docker` runners. Each job is a check the repository
already runs locally, at the tool versions `devbox.json` pins:

| Job                       | What it runs                                                                                                     |
| ------------------------- | ---------------------------------------------------------------------------------------------------------------- |
| Build, vet and test       | `go build`, `go vet` and `go test ./...` with Postgres 17, MinIO and Valkey services and ffmpeg, so the integration tests run |
| Lint                      | `golangci-lint run`                                                                                              |
| Generated code is current | `go tool go-api-gen check`, `buf lint`, then `just gen-contracts` must leave the tree clean                     |
| Modules are tidy          | `go mod tidy` in both modules must leave `go.mod` and `go.sum` unchanged                                         |
| Commits are conventional  | the `commit-msg` hook from `.pre-commit-config.yaml` on each commit and on the pull request title (`scripts/check-commit-msgs.sh`) |
| Helm charts               | `just helm-check`: `helm lint` and `helm template \| kubeconform -strict`                                         |
| Load test scripts         | `k6 inspect` on `loadtest/main.js` (every profile) and `loadtest/seed.js`                                         |
| Image builds              | the monolith's images (monolith, key replacer) through buildkitd on builder; on `main`, pushed to the `streamy` registry by commit and as `main` |
| Service image builds      | the micro-services build's images (gateway and a service per module), as the image builds, published on their own so that one failing cannot hold back the monolith's |
| Publish charts            | on `main` only: both charts, as OCI artefacts at `<version>-g<commit>`, beside the images                         |

## Releases

The Release workflow (`.forgejo/workflows/release.yml`, `scripts/release.sh`)
makes the same release on Forgejo and on the GitHub mirror: notes from the
tag's commits, the tagged tree as a tarball and a zip, and `SHA256SUMS`. The
changelog comes from the conventional commits, grouped by `cliff.toml`.

To release, run Prepare release (`.forgejo/workflows/prepare-release.yml`)
on `main` (Actions, Prepare release, Run workflow), with a version such as
`v1.2.3` or without one, for the next from the commits since the last tag.
It writes `CHANGELOG.md`, commits it to `main` as `chore: release <tag>`,
tags that commit and pushes both, and the tag's push starts the Release
workflow, which publishes.

`just changelog v1.2.3` shows what CI would write, and `just release-assets
<tag>` builds a tag's files into `dist/`. Prepare release pushes as
`streamy-backend-release`, with the `RELEASE_TOKEN` secret: in homelab-infra
that user is the only one `main` lets push and the only one who may push a
`v*` tag. GitHub's release is made as the publisher GitHub App, with a token
minted each run: it needs the `GH_APP_ID` and `GH_REPOSITORY` variables and
the `GH_APP_PRIVATE_KEY` secret. homelab-infra sets all of these.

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
│   └── monolith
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
| Monolith image builds     | builds `deploy/monolith/Containerfile` without pushing it                                                        |

While `go.mod` replaces go-api-gen with a local checkout, CI clones the branch
named by `GO_API_GEN_BRANCH` in the workflow to the same relative path; drop it
with the replace.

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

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
| deploy   | Resources use for deployments. Includes containerfiles and helm charts. |
| internal | Application specific logic.                                             |
| pkg      | Shared logic and general packages                                       |

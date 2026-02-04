# System Design

The applications should be modular enough to support multiple architecture
builds, with simple interfaces being implemented to transition between the
architectures.

## Modules

- [Authentication](./auth.md)

## Inter-module communication

### Monolithic Architecture

In-process call will be used. The shared memory and call-stack will be leveraged
for quick communication. Database foreign key relationships will be used to
ensure data consistency.

### Micro-services

T.B.C

Options:

- avro
- json
- protobuff

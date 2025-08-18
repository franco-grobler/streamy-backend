default:
  just --list

# Start compose stack
[group("Compose")]
compose-start:
  podman-compose -f docker-compose.yaml up -d

# Start compose stack
[group("Compose")]
compose-down:
  podman-compose -f docker-compose.yaml down

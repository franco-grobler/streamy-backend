default:
    just --list

# Start compose stack
[group("Compose")]
compose-start:
    podman-compose up -d

# Stop compose stack
[group("Compose")]
compose-stop:
    podman-compose down --remove-orphans

# Build key replacer image
[group("Podman")]
build-key-replacer:
    podman build \
      --build-arg="MODULE=key-replacer" . \
      -f deploy/Containerfile \
      -t streamy_key-replacer

# Run key replacer image
[group("Podman")]
run-key-replacer: build-key-replacer
    podman run -it --rm streamy_key-replacer


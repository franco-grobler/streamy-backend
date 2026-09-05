# Application entrypoint
ARG GO_VERSION=1.27.1
# Pinned rather than @latest, which tracks a version needing a newer Go than
# GO_VERSION and breaks the build. Bump both together.
ARG AIR_VERSION=v1.67.0

FROM public.ecr.aws/docker/library/golang:${GO_VERSION}-trixie AS air

ARG AIR_VERSION
RUN go install github.com/air-verse/air@${AIR_VERSION}

FROM air AS builder

ARG MODULE
ENV MODULE=${MODULE}

WORKDIR /app

# Download dependencies
COPY go.mod go.sum ./
COPY ./cmd/$MODULE/ ./cmd/$MODULE/
RUN go mod download

# Copy source code
COPY . ./

# Add air
COPY --from=air /go/bin/air /usr/local/bin/air

CMD ["air","--build.cmd","go build -o bin/${MODULE} ./cmd/${MODULE}", "--build.bin", "./bin/${MODULE}"]

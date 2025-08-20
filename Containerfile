# Application entrypoint
ARG GO_VERSION=1.24.6

FROM public.ecr.aws/docker/library/golang:${GO_VERSION}-trixie AS air

RUN go install github.com/air-verse/air@latest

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

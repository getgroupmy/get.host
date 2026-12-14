# Optional: run GET.host itself in a container on a Linux host.
# On macOS run it natively instead (scripts/install-macos.sh) — it then drives OrbStack/Docker Desktop directly.
FROM golang:1.26-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -ldflags "-s -w" -o /gethost ./cmd/gethost

FROM alpine:3.24
RUN apk add --no-cache bash git openssh-client docker-cli docker-cli-buildx docker-cli-compose ca-certificates
COPY --from=build /gethost /usr/local/bin/gethost
# The data directory must be mounted at the SAME path on the host, because the proxy
# and compose projects bind-mount files from it through the host's Docker daemon.
ENV GETHOST_DATA=/var/lib/gethost GETHOST_ADDR=:8000
EXPOSE 8000
ENTRYPOINT ["gethost"]

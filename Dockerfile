# Build
FROM golang:1.27.5-alpine@sha256:116c17d8c68fa18fe4d06e6701246279c4640780f2b45d91282fa33b3bc8e3b1 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=dev
RUN CGO_ENABLED=0 go build -trimpath \
      -ldflags="-s -w -X main.version=${VERSION}" \
      -o /out/teploy-arcade ./cmd/teploy-arcade

# Run
# R70 (audit pass 7): Alpine 3.20 left scheduled support in April 2026;
# 3.24 is a supported branch. The runtime packages (docker-cli,
# ca-certificates, tzdata) re-resolve from 3.24's repos on every build, and
# `apk upgrade` pulls the branch's security fixes for the base packages (musl,
# busybox, openssl, zlib) that the pinned digest predates, so the image scan
# reflects the current branch rather than the day the digest was taken.
FROM alpine:3.24@sha256:294b683cb724975bec92580e1e685676bd4b50bda910ddb8c51d4cabeaec77e6
RUN apk upgrade --no-cache && apk add --no-cache ca-certificates docker-cli tzdata
WORKDIR /app
# The frontend is embedded in the binary, so nothing else ships.
COPY --from=build /out/teploy-arcade /app/teploy-arcade

# State lives on a bind mount, deliberately NOT a named volume: the panel starts
# sibling game containers, and their bind mounts are resolved by the daemon on
# the host. Mount a host directory at the same path in here -
#   -v /var/teploy-arcade:/var/teploy-arcade
# - or pass -data-host so the panel can translate. Otherwise game servers get
# empty directories and boot blank worlds.
EXPOSE 3457

# The agent drives game containers through the host's Docker socket, so it is a
# sibling of the containers it manages, not their parent. The socket has to be
# mounted in for the docker runtime to work:
#   -v /var/run/docker.sock:/var/run/docker.sock
#
# Bind to 0.0.0.0 inside the container; Caddy terminates TLS in front of it.
ENTRYPOINT ["/app/teploy-arcade"]
CMD ["-host", "0.0.0.0", "-port", "3457", "-data", "/var/teploy-arcade"]

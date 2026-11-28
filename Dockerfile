# syntax=docker/dockerfile:1

# Farstar server image.
#
# Holds the `farstar` server binary for the image platform, plus static
# `farstar-agent` builds for linux/amd64 and linux/arm64. The control plane
# uploads the agent into sandboxes of either architecture, so both are always
# included whatever platform the image itself is built for. Each agent ships
# twice, plain and gzip-compressed: the control plane uploads the compressed
# one when the sandbox can decompress it, which is about a third of the size.

ARG GO_VERSION=1.27
ARG ALPINE_VERSION=3.24

# The build stage runs on the build machine's own platform and cross-compiles,
# so multi-platform builds never run the Go toolchain under emulation.
FROM --platform=$BUILDPLATFORM golang:${GO_VERSION}-alpine AS build
WORKDIR /src

COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download

COPY . .

ARG TARGETOS=linux
ARG TARGETARCH
# Reported by `farstar-agent version` and the agent's /v1/info.
ARG VERSION=dev
ENV CGO_ENABLED=0

RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    GOOS=$TARGETOS GOARCH=$TARGETARCH \
      go build -trimpath -ldflags="-s -w" -o /out/farstar ./cmd/farstar

RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    for arch in amd64 arm64; do \
      GOOS=linux GOARCH=$arch \
        go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" \
          -o /out/agents/farstar-agent-linux-$arch ./cmd/farstar-agent \
      || exit 1; \
      gzip -9 -c /out/agents/farstar-agent-linux-$arch \
        > /out/agents/farstar-agent-linux-$arch.gz \
      || exit 1; \
    done

# Alpine rather than distroless: the container health check needs an HTTP
# client (busybox wget), and Kubernetes preStop hooks need `sleep`.
FROM alpine:${ALPINE_VERSION}

RUN addgroup -S -g 65532 farstar \
 && adduser -S -D -H -u 65532 -G farstar -s /sbin/nologin farstar

COPY --from=build /out/farstar /usr/local/bin/farstar
COPY --from=build /out/agents/ /usr/local/share/farstar/agents/

ENV FARSTAR_AGENT_DIR=/usr/local/share/farstar/agents

# control, relay, egress
EXPOSE 8080 8081 8082

USER 65532:65532

ENTRYPOINT ["farstar"]
CMD ["server"]

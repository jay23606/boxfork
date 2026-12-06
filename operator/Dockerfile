# The image of boxfork-operator: the operator, the API service and the node
# agent, one binary in three modes. Build it from the root of the
# repository, because the operator module uses the core module beside it:
#
#   docker build -f operator/Dockerfile -t boxfork-operator:dev .
# The build runs on the builder's own chip type and makes the binary for the
# image's, so a build for both chip types needs no emulator.
# golang:1.26, pinned by digest. To move to a newer image, look up the digest
# of the tag: docker buildx imagetools inspect golang:1.26
FROM --platform=$BUILDPLATFORM golang:1.26@sha256:dd1390438221f8eeb6ac8d2c298a22a55a7212a09d2e66bee100f6103e036d62 AS build
ARG VERSION=dev
ARG TARGETARCH
WORKDIR /src
COPY go.mod ./
COPY internal ./internal
COPY operator/go.mod operator/go.sum ./operator/
WORKDIR /src/operator
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY operator ./
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=linux GOARCH=$TARGETARCH go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /boxfork-operator ./cmd/boxfork-operator

FROM scratch
# The node agent fetches layers from public registries over TLS.
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build /boxfork-operator /usr/local/bin/boxfork-operator
COPY LICENSE /LICENSE
USER 65532:65532
ENTRYPOINT ["/usr/local/bin/boxfork-operator"]

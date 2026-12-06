# The image of boxfork-operator: the operator, the API service and the node
# agent, one binary in three modes. Build it from the root of the
# repository, because the operator module uses the core module beside it:
#
#   docker build -f operator/Dockerfile -t boxfork-operator:dev .
# The build runs on the builder's own chip type and makes the binary for the
# image's, so a build for both chip types needs no emulator.
FROM --platform=$BUILDPLATFORM golang:1.26 AS build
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

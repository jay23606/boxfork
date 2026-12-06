# The image of boxfork-control, the control service: one address for many
# daemons (docs/clusters.md). Build it from the root of the repository,
# because the control module uses the core module beside it:
#
#   docker build -f control/Dockerfile -t boxfork-control:dev .
#   docker run -d --name boxfork-control -p 7443:7443 \
#     -v /var/lib/boxfork-control:/var/lib/boxfork-control \
#     -v /etc/boxfork-control:/etc/boxfork-control:ro \
#     boxfork-control:dev serve --listen 0.0.0.0:7443 \
#     --data-dir /var/lib/boxfork-control \
#     --tls-cert /etc/boxfork-control/cert.pem --tls-key /etc/boxfork-control/key.pem
#
# The build runs on the builder's own chip type and makes the binary for the
# image's.
FROM --platform=$BUILDPLATFORM golang:1.26 AS build
ARG VERSION=dev
ARG TARGETARCH
WORKDIR /src
COPY go.mod ./
COPY internal ./internal
COPY control/go.mod control/go.sum ./control/
WORKDIR /src/control
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY control ./
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=linux GOARCH=$TARGETARCH go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /boxfork-control ./cmd/boxfork-control

FROM scratch
COPY --from=build /boxfork-control /usr/local/bin/boxfork-control
COPY LICENSE /LICENSE
# Where "docker exec boxfork-control boxfork-control token <name>" keeps the
# join tokens: the same directory as the service.
ENV BOXFORK_CONTROL_DATA_DIR=/var/lib/boxfork-control
EXPOSE 7080
ENTRYPOINT ["/usr/local/bin/boxfork-control"]
# The address is inside the container; who can reach it is decided by the -p
# option of "docker run". Publish it on 127.0.0.1 unless it is served over
# HTTPS (--tls-cert, --tls-key), as above.
CMD ["serve", "--listen", "0.0.0.0:7080", "--data-dir", "/var/lib/boxfork-control"]

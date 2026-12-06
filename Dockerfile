# The boxfork daemon as a container image, for people who run everything in
# containers. It drives the Docker of the machine it runs on, through that
# machine's Docker socket:
#
#   docker build -t boxfork .
#   docker run -d --name boxfork --restart unless-stopped \
#     -v /var/run/docker.sock:/var/run/docker.sock \
#     -v /var/lib/boxfork:/var/lib/boxfork \
#     -p 127.0.0.1:7070:7070 boxfork
#   sudo cat /var/lib/boxfork/api-key
#
# Whoever can reach the Docker socket controls the machine, so this container
# is as trusted as root on it. gVisor is still installed on the machine, not
# in the image ("scripts/install.sh --engine-only" does that and nothing
# else). The image has no NVIDIA tools, so it offers no GPUs, and from inside
# a container the daemon cannot set the machine's firewall, so it does not
# keep sandboxes from a cloud's metadata service: on a GPU machine or a cloud
# machine use scripts/install.sh instead, or see docs/install.md.
# The build runs on the builder's own chip type and makes the binary for the
# image's: docker buildx build --platform linux/amd64,linux/arm64 .
# golang:1.26, pinned by digest. To move to a newer image, look up the digest
# of the tag: docker buildx imagetools inspect golang:1.26
FROM --platform=$BUILDPLATFORM golang:1.26@sha256:dd1390438221f8eeb6ac8d2c298a22a55a7212a09d2e66bee100f6103e036d62 AS build
ARG VERSION=dev
ARG TARGETARCH
WORKDIR /src
COPY go.mod ./
COPY cmd ./cmd
COPY internal ./internal
# The helper that goes into every sandbox is built first, for both chip
# types, because the daemon carries it inside itself.
RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags "-s -w" -o internal/guestbin/bin/boxfork-guest-linux-amd64 ./cmd/boxfork-guest \
 && CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags "-s -w" -o internal/guestbin/bin/boxfork-guest-linux-arm64 ./cmd/boxfork-guest \
 && CGO_ENABLED=0 GOOS=linux GOARCH=$TARGETARCH go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /boxfork ./cmd/boxfork

FROM scratch
COPY --from=build /boxfork /usr/local/bin/boxfork
COPY LICENSE /LICENSE
# Where the CLI in this image finds the daemon and its key, for
# "docker exec boxfork boxfork info".
ENV BOXFORK_DATA_DIR=/var/lib/boxfork
EXPOSE 7070
ENTRYPOINT ["/usr/local/bin/boxfork"]
# The address is inside the container; who can reach it is decided by the -p
# option of "docker run". Publish it on 127.0.0.1 unless it is served over
# HTTPS (--tls-cert, --tls-key).
CMD ["serve", "--listen", "0.0.0.0:7070", "--data-dir", "/var/lib/boxfork"]

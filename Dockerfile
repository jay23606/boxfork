# The agentbox daemon as a container image, for people who run everything in
# containers. It drives the Docker of the machine it runs on, through that
# machine's Docker socket:
#
#   docker build -t agentbox .
#   docker run -d --name agentbox --restart unless-stopped \
#     -v /var/run/docker.sock:/var/run/docker.sock \
#     -v /var/lib/agentbox:/var/lib/agentbox \
#     -p 127.0.0.1:7070:7070 agentbox
#   sudo cat /var/lib/agentbox/api-key
#
# Whoever can reach the Docker socket controls the machine, so this container
# is as trusted as root on it. gVisor is still installed on the machine, not
# in the image ("scripts/install.sh --engine-only" does that and nothing
# else). The image has no NVIDIA tools, so it offers no GPUs, and from inside
# a container the daemon cannot set the machine's firewall, so it does not
# keep sandboxes from a cloud's metadata service: on a GPU machine or a cloud
# machine use scripts/install.sh instead, or see docs/install.md.
FROM golang:1.26 AS build
ARG VERSION=dev
WORKDIR /src
COPY go.mod ./
COPY cmd ./cmd
COPY internal ./internal
# The helper that goes into every sandbox is built first, for both chip
# types, because the daemon carries it inside itself.
RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags "-s -w" -o internal/guestbin/bin/agentbox-guest-linux-amd64 ./cmd/agentbox-guest \
 && CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags "-s -w" -o internal/guestbin/bin/agentbox-guest-linux-arm64 ./cmd/agentbox-guest \
 && CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /agentbox ./cmd/agentbox

FROM scratch
COPY --from=build /agentbox /usr/local/bin/agentbox
COPY LICENSE /LICENSE
# Where the CLI in this image finds the daemon and its key, for
# "docker exec agentbox agentbox info".
ENV AGENTBOX_DATA_DIR=/var/lib/agentbox
EXPOSE 7070
ENTRYPOINT ["/usr/local/bin/agentbox"]
# The address is inside the container; who can reach it is decided by the -p
# option of "docker run". Publish it on 127.0.0.1 unless it is served over
# HTTPS (--tls-cert, --tls-key).
CMD ["serve", "--listen", "0.0.0.0:7070", "--data-dir", "/var/lib/agentbox"]

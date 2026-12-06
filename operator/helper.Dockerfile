# The helper image. The init container of each sandbox pod runs it with an
# empty directory at /.boxfork, and it copies the boxfork helper there; the
# sandbox's own container then has the helper at /.boxfork/guest whatever
# its image. Build it from the root of the repository:
#
#   docker build -f operator/helper.Dockerfile -t boxfork-helper:dev .
# The build runs on the builder's own chip type and makes the helper for the
# image's.
# golang:1.26, pinned by digest. To move to a newer image, look up the digest
# of the tag: docker buildx imagetools inspect golang:1.26
FROM --platform=$BUILDPLATFORM golang:1.26@sha256:dd1390438221f8eeb6ac8d2c298a22a55a7212a09d2e66bee100f6103e036d62 AS build
ARG TARGETARCH
WORKDIR /src
COPY go.mod ./
COPY internal ./internal
COPY cmd/boxfork-guest ./cmd/boxfork-guest
RUN CGO_ENABLED=0 GOOS=linux GOARCH=$TARGETARCH go build -trimpath -ldflags "-s -w" -o /boxfork-guest ./cmd/boxfork-guest

# busybox for its cp: the helper is a static binary and needs nothing else.
# busybox:1.37, pinned by digest, as golang above.
FROM busybox:1.37@sha256:a7dbc319b1438115a207e11930dc4bb3e643dcb3ec0bdd694bb36cd8fad289ec
COPY --from=build /boxfork-guest /boxfork-guest
COPY LICENSE /LICENSE
USER 65532:65532
ENTRYPOINT ["cp", "/boxfork-guest", "/.boxfork/guest"]

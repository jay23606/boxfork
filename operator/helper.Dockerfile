# The helper image. The init container of each sandbox pod runs it with an
# empty directory at /.boxfork, and it copies the boxfork helper there; the
# sandbox's own container then has the helper at /.boxfork/guest whatever
# its image. Build it from the root of the repository:
#
#   docker build -f operator/helper.Dockerfile -t boxfork-helper:dev .
# The build runs on the builder's own chip type and makes the helper for the
# image's.
FROM --platform=$BUILDPLATFORM golang:1.26 AS build
ARG TARGETARCH
WORKDIR /src
COPY go.mod ./
COPY internal ./internal
COPY cmd/boxfork-guest ./cmd/boxfork-guest
RUN CGO_ENABLED=0 GOOS=linux GOARCH=$TARGETARCH go build -trimpath -ldflags "-s -w" -o /boxfork-guest ./cmd/boxfork-guest

# busybox for its cp: the helper is a static binary and needs nothing else.
FROM busybox:1.37
COPY --from=build /boxfork-guest /boxfork-guest
COPY LICENSE /LICENSE
USER 65532:65532
ENTRYPOINT ["cp", "/boxfork-guest", "/.boxfork/guest"]

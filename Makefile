GUEST_OUT := internal/guestbin/bin
GUEST_FLAGS := -trimpath -ldflags "-s -w"
# The version a build reports. A release sets it: make dist VERSION=0.1.0
VERSION ?= dev
# The https address the release will be served from. Given, it is written
# into the installer and the first-boot script of the release, which then
# need no --from and no editing:
#   make dist VERSION=0.1.0 RELEASE=https://example.com/boxfork/0.1.0
RELEASE ?=

# Keeps the builder out of a release archive: no Mac file attributes, which
# tar on Linux warns about, and root as the owner in place of whoever built
# it. The two kinds of tar spell the owner differently.
# The time of the files in a release archive: the time of the commit, so
# that two builds of one commit give the same archive. Empty outside a git
# checkout, and the files then keep the time of the build.
SOURCE_DATE ?= $(shell TZ=UTC0 git log -1 --format=%cd --date=format-local:%Y-%m-%dT%H:%M:%SZ 2>/dev/null)
TAR_PLAIN := --no-xattrs $(shell tar --version 2>/dev/null | grep -q bsdtar && echo "--no-mac-metadata --uid 0 --gid 0 --uname root --gname root" || echo "--owner=root --group=root")

.PHONY: all guest build control dist test test-go test-control test-operator test-python test-typescript test-install test-openenv testserver docs-check clean

all: build

# The helper that runs inside every sandbox, for both chip types. It is
# embedded into the daemon, so it must be built first.
guest:
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build $(GUEST_FLAGS) -o $(GUEST_OUT)/boxfork-guest-linux-amd64 ./cmd/boxfork-guest
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build $(GUEST_FLAGS) -o $(GUEST_OUT)/boxfork-guest-linux-arm64 ./cmd/boxfork-guest

build: guest
	go build -trimpath -ldflags "-X main.version=$(VERSION)" -o bin/boxfork ./cmd/boxfork

# The control service: one address for many daemons. It is a module of its
# own, control/, because its SQLite driver is the one package from outside
# the standard library; the daemon keeps none.
control: guest
	cd control && go build -trimpath -ldflags "-X main.version=$(VERSION)" -o ../bin/boxfork-control ./cmd/boxfork-control

# What a release holds: the daemon for Linux on both chip types, each as an
# archive with its checksum beside it, the installer, and the script a cloud
# machine runs at its first boot. scripts/install.sh takes any of the
# archives with --from; published at an https address, the folder is what
# the first-boot script installs from.
dist: guest
	rm -rf dist && mkdir -p dist/amd64 dist/arm64
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags "-s -w -X main.version=$(VERSION)" -o dist/amd64/boxfork ./cmd/boxfork
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags "-s -w -X main.version=$(VERSION)" -o dist/arm64/boxfork ./cmd/boxfork
	cp LICENSE dist/amd64/ && cp LICENSE dist/arm64/
	# Fixed modes and times, the files in a fixed order, and no time in the
	# gzip header (gzip -n): the same commit gives the same archive.
	chmod 755 dist/amd64/boxfork dist/arm64/boxfork && chmod 644 dist/amd64/LICENSE dist/arm64/LICENSE
	if [ -n "$(SOURCE_DATE)" ]; then touch -d "$(SOURCE_DATE)" dist/amd64/boxfork dist/amd64/LICENSE dist/arm64/boxfork dist/arm64/LICENSE; fi
	for a in amd64 arm64; do \
		tar $(TAR_PLAIN) -cf dist/boxfork-linux-$$a.tar -C dist/$$a boxfork LICENSE && gzip -n dist/boxfork-linux-$$a.tar || exit 1; \
	done
	cp scripts/install.sh LICENSE dist/
	# Given a release address, the installer of the release takes the archive
	# from there when it is run without --from.
	if [ -n "$(RELEASE)" ]; then \
		awk -v rel="$(RELEASE)" '/^RELEASE_URL=/ { print "RELEASE_URL=\"$${BOXFORK_RELEASE_URL:-" rel "}\""; next } { print }' scripts/install.sh > dist/install.sh; \
		grep -qxF 'RELEASE_URL="$${BOXFORK_RELEASE_URL:-$(RELEASE)}"' dist/install.sh; \
	fi
	cd dist && for f in boxfork-linux-amd64.tar.gz boxfork-linux-arm64.tar.gz install.sh; do \
		if command -v sha256sum >/dev/null 2>&1; then sha256sum $$f; else shasum -a 256 $$f; fi > $$f.sha256; \
	done
	# The first-boot script of a release carries the checksums of that
	# release's installer and archives: a machine started with it installs
	# those files or nothing.
	awk -v i="$$(cut -d' ' -f1 dist/install.sh.sha256)" \
	    -v a="$$(cut -d' ' -f1 dist/boxfork-linux-amd64.tar.gz.sha256)" \
	    -v r="$$(cut -d' ' -f1 dist/boxfork-linux-arm64.tar.gz.sha256)" \
	    -v rel="$(RELEASE)" ' \
		/^RELEASE=/ && rel != "" { print "RELEASE=\"$${RELEASE:-" rel "}\""; next } \
		/^INSTALL_SHA256=/ { print "INSTALL_SHA256=\"$${INSTALL_SHA256:-" i "}\""; next } \
		/^ARCHIVE_SHA256_AMD64=/ { print "ARCHIVE_SHA256_AMD64=\"$${ARCHIVE_SHA256_AMD64:-" a "}\""; next } \
		/^ARCHIVE_SHA256_ARM64=/ { print "ARCHIVE_SHA256_ARM64=\"$${ARCHIVE_SHA256_ARM64:-" r "}\""; next } \
		{ print }' scripts/cloud-startup.sh > dist/cloud-startup.sh
	chmod +x dist/cloud-startup.sh
	grep -c '^[A-Z_]*SHA256[A-Z0-9_]*="$${[A-Z0-9_]*:-[0-9a-f]\{64\}}"$$' dist/cloud-startup.sh | grep -qx 3
	# No checksum file for the first-boot script: it is pasted into a cloud's
	# console, often after its release address was filled in by hand, and a
	# checksum of the file as built would then be of another file.
	rm -rf dist/amd64 dist/arm64
	ls -l dist

test: test-go test-control test-operator test-python test-typescript test-install

test-go: guest
	go vet ./...
	go test -race -count=1 ./...

test-control: guest
	cd control && go vet ./... && go test -race -count=1 ./...

# The Kubernetes operator, a module of its own. Its tests use fake clients
# and a fake containerd; they need no cluster.
test-operator: guest
	cd operator && go vet ./... && go test -race -count=1 ./...

# The daemon's real API on an in-memory engine, for the SDK tests. Its
# sandboxes are not isolated; it is for tests only.
testserver:
	go build -o bin/boxfork-testserver ./cmd/boxfork-testserver

test-python: testserver
	cd sdk/python && python3 -W error -m unittest discover -s tests -v

# The provider of OpenEnv, a package of its own in integrations/openenv.
# It is not a part of "make test": it needs the openenv package from PyPI
# and Python 3.10, and the required jobs of CI have neither. The job "a
# provider of OpenEnv" of e2e.yml runs it.
test-openenv: testserver
	cd integrations/openenv && python3 -W error -m unittest discover -s tests -v

# A fresh clone has no node_modules: install the locked packages one time.
test-typescript: testserver
	cd sdk/typescript && { [ -d node_modules ] || bun install --frozen-lockfile; } && bun run typecheck && bun test

# The installer against stand-ins for Docker, gVisor, the NVIDIA tools and
# systemd; nothing is installed. Run under dash as well where there is one,
# because the installer has to work in a plain POSIX shell.
test-install:
	sh scripts/install_test.sh
	if command -v dash >/dev/null 2>&1; then TEST_SH=dash sh scripts/install_test.sh; fi

# The mechanical writing rules of docs/STYLE.md for every page of the
# documentation, and the links between the pages.
docs-check:
	git ls-files -co --exclude-standard '*.md' | grep -v '^sdk/typescript/' | xargs python3 -I scripts/ste_check.py
	git ls-files -co --exclude-standard '*.md' | grep -v '^sdk/typescript/' | xargs python3 -I scripts/docs_links.py

clean:
	rm -rf bin dist $(GUEST_OUT)/boxfork-guest-*

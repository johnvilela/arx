.PHONY: setup dev prod release check check-fast vet cover race vuln browser-test install-test app-test vps vps-stop vps-reset vps-test

# The version of the vulnerability scanner.
GOVULNCHECK := golang.org/x/vuln/cmd/govulncheck@v1.11.0

# A static binary: it runs on any Linux server of the same architecture.
# The tag leaves HTTP/2 out, 0.6 MB: the proxy speaks HTTP/1.1 to arx, and
# arx speaks it to GitHub.
BUILD = CGO_ENABLED=0 go build -trimpath -tags nethttpomithttp2 -ldflags="-s -w -X arx/src/web.expectedProxy=$(TRAEFIK_VERSION)"

# The archive of Traefik for the tests. install.sh has the version and the checksum.
TRAEFIK_VERSION := $(shell sed -n 's/^traefik_version=//p' install.sh)
TRAEFIK := .cache/traefik_$(TRAEFIK_VERSION)_linux_$(shell go env GOARCH).tar.gz

# Turn on the commit hook. Run it one time after a clone.
setup:
	git config core.hooksPath .githooks

dev:
	ARX_DB=arx-dev.db go run ./src admin --if-missing
	ARX_DB=arx-dev.db go run ./src

prod:
	$(BUILD) -o bin/arx ./src

# The files of a GitHub release: install.sh downloads them.
release:
	rm -rf dist
	GOARCH=amd64 $(BUILD) -o dist/arx-linux-amd64 ./src
	GOARCH=arm64 $(BUILD) -o dist/arx-linux-arm64 ./src
	cd dist && sha256sum arx-* > checksums.txt

# The check before a push: some minutes. Run it with 'make -j check' to run
# the parts at the same time.
check: check-fast race install-test

# The check for each commit: some seconds. The full check also runs the race
# detector and boots real Linux servers.
check-fast: vet cover vuln browser-test

vet:
	go vet -tags browser,install,vps ./...
	@test -z "$$(gofmt -l src test)" || { gofmt -d src test; exit 1; }

# Fail when a test fails or when one statement has no test.
cover:
	go test -timeout 120s -coverprofile=cover.out ./...
	@! grep ' 0$$' cover.out

# The race detector also follows SQLite: each test database is about 25
# times slower with it. So it runs before a push, and not for each commit.
race:
	go test -race -timeout 300s ./...

vuln:
	go run $(GOVULNCHECK) ./...

$(TRAEFIK):
	mkdir -p $(@D)
	curl -fsSL https://github.com/traefik/traefik/releases/download/$(TRAEFIK_VERSION)/$(@F) -o $@.new
	grep -q "$$(sha256sum <$@.new | cut -d ' ' -f 1)" install.sh
	mv $@.new $@

# Run the JavaScript of the pages in a real browser. It needs Chromium or Chrome.
browser-test:
	go test -count=1 -tags browser -timeout 120s -run 'Page|Forms|User' ./src/web

# Run install.sh on real distributions, in containers. It needs Docker.
install-test: release $(TRAEFIK)
	go test -count=1 -tags install ./test/install ./src/deploy ./src/runner ./src/web

# Give a public domain to an app on one real server, in a container. The
# server stays between the runs, so only the first run is slow. 'make
# install-test' runs it too. 'docker kill arx-app-test' removes the server.
app-test: release $(TRAEFIK)
	go test -count=1 -tags install -run '^TestApp$$' ./test/install

# Enter a test server on this PC, like a new VPS. It needs Docker.
vps: release $(TRAEFIK)
	@sh test/vps/vps.sh ssh

# Stop the test server and keep its data: 'make vps' starts it again.
vps-stop:
	@sh test/vps/vps.sh stop

# Delete the test server: the next 'make vps' starts from zero.
vps-reset:
	@sh test/vps/vps.sh reset

vps-test: release $(TRAEFIK)
	go test -count=1 -tags vps ./test/vps

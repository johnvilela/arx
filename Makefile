.PHONY: setup dev prod release check vet cover vuln install-test

# The version of the vulnerability scanner.
GOVULNCHECK := golang.org/x/vuln/cmd/govulncheck@v1.11.0

# A static binary: it runs on any Linux server of the same architecture.
BUILD := CGO_ENABLED=0 go build -trimpath -ldflags="-s -w"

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

# Run it with 'make -j check' to run the parts at the same time.
check: vet cover vuln install-test

vet:
	go vet -tags install ./...
	@test -z "$$(gofmt -l src test)" || { gofmt -d src test; exit 1; }

# Fail when a test fails or when one statement has no test.
cover:
	go test -race -timeout 60s -coverprofile=cover.out ./...
	@! grep ' 0$$' cover.out

vuln:
	go run $(GOVULNCHECK) ./...

# Run install.sh on real distributions, in containers. It needs Docker.
install-test: release
	go test -count=1 -tags install ./test/install

.PHONY: setup dev prod check vet cover vuln

# The version of the vulnerability scanner.
GOVULNCHECK := golang.org/x/vuln/cmd/govulncheck@v1.1.4

# Turn on the commit hook. Run it one time after a clone.
setup:
	git config core.hooksPath .githooks

dev:
	ARX_DB=arx-dev.db go run ./src

# A static binary: it runs on any Linux server of the same architecture.
prod:
	CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o bin/arx ./src

# Run it with 'make -j check' to run the parts at the same time.
check: vet cover vuln

vet:
	go vet ./...
	@test -z "$$(gofmt -l src)" || { gofmt -d src; exit 1; }

# Fail when a test fails or when one statement has no test.
cover:
	go test -race -coverprofile=cover.out ./...
	@! grep ' 0$$' cover.out

vuln:
	go run $(GOVULNCHECK) ./...

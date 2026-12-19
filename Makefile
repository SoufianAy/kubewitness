BIN     := bin/kubewitness
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
COMMIT  ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo none)
LDFLAGS := -s -w \
	-X github.com/SoufianAy/kubewitness/internal/version.Version=$(VERSION) \
	-X github.com/SoufianAy/kubewitness/internal/version.Commit=$(COMMIT)

.PHONY: all build test lint fmt tidy vuln check clean e2e e2e-up e2e-deploy e2e-test e2e-down

all: check build

build:
	CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o $(BIN) ./cmd/kubewitness

test:
	go test -race ./...

lint:
	golangci-lint run

fmt:
	gofmt -w .

tidy:
	go mod tidy

vuln:
	go run golang.org/x/vuln/cmd/govulncheck@latest ./...

# What CI runs, minus the linter if it is not installed locally.
check:
	go mod tidy -diff
	test -z "$$(gofmt -l .)"
	go vet ./...
	go test -race ./...

clean:
	rm -rf bin dist

# End-to-end tests against kind (docs/testing.md).
# K8S selects the Kubernetes minor version, PROFILE minimal|full.
K8S     ?= $(shell . test/e2e/versions.env && echo $$K8S_DEFAULT)
PROFILE ?= minimal

e2e: ## up + deploy + test
	hack/e2e.sh all $(K8S) $(PROFILE)

e2e-up:
	hack/e2e.sh up $(K8S) $(PROFILE)

e2e-deploy:
	hack/e2e.sh deploy $(K8S) $(PROFILE)

e2e-test:
	hack/e2e.sh test $(K8S) $(PROFILE)

e2e-down:
	hack/e2e.sh down $(K8S)

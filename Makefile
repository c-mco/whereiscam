.PHONY: run build test test-deploy clean deploy deploy-status promote rollback

run:
	go run ./cmd/api

VERSION ?= $(shell git rev-parse HEAD 2>/dev/null || echo dev)

build:
	mkdir -p bin
	go build -ldflags "-X main.version=$(VERSION)" -o bin/whereiscam ./cmd/api

test:
	go test -v ./...

# Runs scripts/deploy.sh against a fake launchd, nginx and GitHub (Linux or macOS; needs nginx).
test-deploy:
	scripts/test-deploy.sh

clean:
	rm -rf bin

# Production deploys happen by themselves (scripts/deploy.sh via launchd). These run it by hand on stewart.
deploy:
	scripts/deploy.sh --force

deploy-status:
	scripts/deploy.sh --status

promote:
	scripts/deploy.sh --promote

rollback:
	scripts/deploy.sh --rollback

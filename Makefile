.PHONY: run build test clean deploy deploy-status

run:
	go run ./cmd/api

build:
	mkdir -p bin
	go build -o bin/whereiscam ./cmd/api

test:
	go test -v ./...

clean:
	rm -rf bin

# Production deploys happen by themselves (scripts/deploy.sh via launchd). These run it by hand on stewart.
deploy:
	scripts/deploy.sh --force

deploy-status:
	scripts/deploy.sh --status

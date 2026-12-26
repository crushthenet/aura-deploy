VERSION ?= 0.1.0-dev
LDFLAGS := -s -w -X github.com/crushthenet/aura-deploy/internal/cli.Version=$(VERSION)

.PHONY: vet build test release clean

vet:
	go vet ./...

build:
	go build -trimpath -ldflags="$(LDFLAGS)" -o bin/aura-deploy ./cmd/aura-deploy

test:
	go test -race -count=1 ./...

release:
	mkdir -p dist
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="$(LDFLAGS)" -o dist/aura-deploy-linux-amd64 ./cmd/aura-deploy
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags="$(LDFLAGS)" -o dist/aura-deploy-linux-arm64 ./cmd/aura-deploy
	cd dist && sha256sum aura-deploy-linux-amd64 aura-deploy-linux-arm64 > SHA256SUMS.txt

clean:
	rm -rf bin dist

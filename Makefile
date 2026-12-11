VERSION  ?= $(shell git describe --tags --always --dirty 2>/dev/null | sed 's/^v//')
REVISION ?= $(shell git rev-parse --short HEAD 2>/dev/null)
IMAGE    ?= ghcr.io/toggleboxcloud/fleeting-plugin-togglebox
LDFLAGS  := -s -w -X main.version=$(VERSION) -X main.revision=$(REVISION)
ARTIFACT := go run gitlab.com/gitlab-org/fleeting/fleeting-artifact/cmd/fleeting-artifact@v0.0.0-20261202062547-64b660b2eb34

.PHONY: test build release clean

test:
	go vet ./...
	go test -skip Integration ./...

# dist/<os>/<arch>/plugin is the layout fleeting-artifact publishes.
build:
	for arch in amd64 arm64; do \
		CGO_ENABLED=0 GOOS=linux GOARCH=$$arch go build -trimpath -ldflags "$(LDFLAGS)" \
			-o dist/linux/$$arch/plugin ./cmd/fleeting-plugin-togglebox || exit 1; \
	done

# Needs a prior `fleeting-artifact login` (or docker login) to the registry.
release: build
	$(ARTIFACT) release -dir dist $(IMAGE):$(VERSION)

clean:
	rm -rf dist

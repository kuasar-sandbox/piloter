VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
IMAGE ?= pilot/pilot-ctl:$(VERSION)
.PHONY: build test integration image
build:
	CGO_ENABLED=0 go build -trimpath -buildvcs=false -ldflags "-s -w -X main.version=$(VERSION)" -o bin/pilot-ctl ./cmd/pilot-ctl
test:
	go vet ./...
	go test -race -count=1 ./...
	python3 -B test/test_quickstart.py
	python3 -B test/test_backup.py
integration: build
	test/setup.sh ./bin/pilot-ctl
image: build
	install -m 0644 $(or $(CA_BUNDLE),/etc/ssl/certs/ca-certificates.crt) bin/ca-certificates.crt
	docker build -t $(IMAGE) .

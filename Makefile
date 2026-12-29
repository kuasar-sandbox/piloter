VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
IMAGE ?= pilot/pilot-ctl:$(VERSION)
.PHONY: build test integration image node-bundle
build:
	CGO_ENABLED=0 go build -trimpath -buildvcs=false -ldflags "-s -w -X main.version=$(VERSION)" -o bin/pilot-ctl ./cmd/pilot-ctl
test:
	go vet ./...
	go test -race -count=1 ./...
	python3 -B test/test_quickstart.py
	python3 -B test/test_backup.py
	python3 -B test/test_qualify.py
integration: build
	test/setup.sh ./bin/pilot-ctl
image: build
	install -m 0644 $(or $(CA_BUNDLE),/etc/ssl/certs/ca-certificates.crt) bin/ca-certificates.crt
	docker build -t $(IMAGE) .

# Independently installed host service. Never include it in the Operator image.
node-bundle:
	sha256sum -c config/node/worker-v1.sha256
	mkdir -p bin dist
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -buildvcs=false -ldflags "-s -w" -o bin/worker-device-plugin ./cmd/worker-device-plugin
	tar -czf dist/worker-node-linux-amd64.tar.gz LICENSE bin/worker-device-plugin docs/device-plugin.md docs/managed-workers.md config/node/worker-device-plugin.service config/node/worker-v1.json config/node/worker-v1.sha256 config/node/install.sh config/node/admission.yaml
	cd dist && sha256sum worker-node-linux-amd64.tar.gz > worker-node-linux-amd64.tar.gz.sha256

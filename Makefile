IMAGE_REPO    ?= ghcr.io/ardikabs/hibernator-cost-model
IMAGE_TAG     ?= v1
OUTPUT_DIR    ?= dist/rates
REGIONS       ?= all
CONCURRENCY   ?= 2

.PHONY: test vet build-copy generate docker-build

test:
	go test -race ./...

vet:
	go vet ./...

build-copy:
	CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o bin/copy ./cmd/copy

generate:
	go run ./cmd/generate \
		--output-dir $(OUTPUT_DIR) \
		--regions $(REGIONS) \
		--concurrency $(CONCURRENCY)

docker-build:
	docker build -t $(IMAGE_REPO):$(IMAGE_TAG) .

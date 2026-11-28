IMAGE ?= hugmouse/vpub-plus:latest
PLATFORMS ?= linux/amd64,linux/arm/v7,linux/arm64
BUILDER ?= vpub-builder

.PHONY: build builder image scan

build:
	go build -o bin/vpub main.go

# The default "docker" driver supports neither multi-platform builds nor
# attestations with the classic image store. Using dedicated here
builder:
	@docker buildx inspect $(BUILDER) >/dev/null 2>&1 || \
		docker buildx create --name $(BUILDER) --driver docker-container

image: builder
	docker buildx build \
		--builder $(BUILDER) \
		--platform $(PLATFORMS) \
		--sbom=true \
		--provenance=mode=max \
		--tag $(IMAGE) \
		--push \
		.

scan:
	docker scout quickview $(IMAGE)
	docker scout cves $(IMAGE)

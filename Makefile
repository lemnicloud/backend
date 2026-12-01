# make: cross-compile for the FreeBSD host. make deploy: back up, install the
# binary and this repo's playbook, run the playbook. Steps: docs/deploy.md.
HOST   ?= edge.lemniskett.moe
GOOS   ?= freebsd
GOARCH ?= amd64
APP    ?= /data/srv/apps/angelcloud-backend.service
BIN    := angelcloud-backend
TMP    := /tmp/angelcloud-backend-deploy

.PHONY: all deploy proto proto-check api-lint cli abcli deploy-cli

# Pinned beside go.mod. proto-check regenerates and fails if the committed files differ.
PROTOC_GEN_GO := google.golang.org/protobuf/cmd/protoc-gen-go@v1.36.10
PROTOC_GEN_GO_GRPC := google.golang.org/grpc/cmd/protoc-gen-go-grpc@v1.5.1

proto:
	GOBIN=$(CURDIR)/.bin go install $(PROTOC_GEN_GO)
	GOBIN=$(CURDIR)/.bin go install $(PROTOC_GEN_GO_GRPC)
	PATH=$(CURDIR)/.bin:$$PATH protoc --go_out=. --go_opt=module=angelcloud/backend --go-grpc_out=. --go-grpc_opt=module=angelcloud/backend api/runner/v1/runner.proto api/edge/v1/edge.proto api/storage/v1/storage.proto
	rm -rf .bin

proto-check: proto
	git diff --exit-code -- api/runner/v1/runner.pb.go api/runner/v1/runner_grpc.pb.go api/edge/v1/edge.pb.go api/edge/v1/edge_grpc.pb.go api/storage/v1/storage.pb.go api/storage/v1/storage_grpc.pb.go

# Validates api/openapi.yaml, the API reference the backend embeds and serves.
REDOCLY := @redocly/cli@2.85.0
api-lint:
	REDOCLY_TELEMETRY=off bunx --bun $(REDOCLY) lint api/openapi.yaml --config api/redocly.yaml

all:
	GOOS=$(GOOS) GOARCH=$(GOARCH) CGO_ENABLED=0 go build -o $(BIN) .

# Build versioned abcli binaries with the same embedded spec as the backend.
cli: abcli

abcli:
	mkdir -p dist/abcli
	@set -e; version=$$(git describe --tags --always --dirty); \
	for os in darwin linux windows freebsd; do \
		for arch in amd64 arm64; do \
			name=abcli-$$os-$$arch; \
			if [ "$$os" = windows ]; then name=$$name.exe; fi; \
			GOOS=$$os GOARCH=$$arch CGO_ENABLED=0 go build -trimpath -ldflags "-X main.version=$$version" -o "dist/abcli/$$name" ./cmd/abcli; \
		done; \
	done; \
	printf '%s\n' "$$version" > dist/abcli/version.txt
	cd dist/abcli && shasum -a 256 abcli-* > SHA256SUMS

deploy-cli: cli
	sh deploy/cli/deploy.sh "$(HOST)" "$(APP)"

deploy: all
	ssh $(HOST) 'rm -rf $(TMP) && mkdir -m 0700 $(TMP)'
	scp -q $(BIN) deploy/angelcloud-backend.service/ansible.yaml $(HOST):$(TMP)/
	printf '%s\n' "$$REMOTE" | ssh $(HOST) 'sudo sh -s'

define REMOTE
set -eu
A=$(APP)
K=$$A/data/backup-$$(date -u +%Y%m%dT%H%M%SZ)
mkdir -p -m 0700 "$$K"
bk() { [ ! -e "$$1" ] || cp -p "$$1" "$$K/"; }
bk "$$A/bin/$(BIN)"
bk "$$A/ansible.yaml"
sqlite3 "$$A/data/pb/data.db" ".backup '$$K/data.db'"
echo "backup: $$K"
install -m 0755 -o root -g wheel $(TMP)/$(BIN) "$$A/bin/$(BIN)"
install -m 0644 -o root -g wheel $(TMP)/ansible.yaml "$$A/ansible.yaml"
rm -rf $(TMP)
cd "$$A"
ansible-playbook ansible.yaml
service angelcloud_backend status
i=0
until fetch -qo - http://127.0.0.1:3000/api/health; do i=$$((i + 1)); [ $$i -lt 30 ] || exit 1; sleep 1; done
echo
endef
export REMOTE

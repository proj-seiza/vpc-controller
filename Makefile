GO ?= go
BIN ?= bin/vpcctl
LAB ?= test/lab/lab.clab.yml
SPEC ?= test/spec/lab.json

.PHONY: all bpf build test test-privileged e2e e2e-docker e2e-clab-container clab-bin vet fmt plan lab-up lab-down clean

all: build

# Rebuilds the XDP object embedded in pkg/xdp. Needs docker (clang runs in a
# container); the result is committed so that a plain "go build" works.
bpf:
	./scripts/build-bpf.sh

build:
	CGO_ENABLED=0 $(GO) build -o $(BIN) ./cmd/vpcctl

# Unit tests: validation, planning, config rendering, the vtysh pipe client and
# the FRR output parsers. No privileges required.
test:
	$(GO) test ./...

# Runs the netlink driver against a throwaway network namespace. Needs
# CAP_SYS_ADMIN + CAP_NET_ADMIN (root in a privileged container).
test-privileged:
	VPC_NETLINK_TESTS=1 $(GO) test ./pkg/netlinkd/ -run TestDriverInNetns -v

# Deploys the containerlab fabric, applies the spec and checks connectivity.
# Needs containerlab in PATH and root (CAP_NET_ADMIN for the veth pairs).
e2e: build
	$(GO) test -tags containerlab ./test/e2e/ -v -timeout 28m

# Same suite, but the topology is built with plain docker networks (no root).
e2e-docker: build
	VPC_LAB_BACKEND=docker $(GO) test -tags containerlab ./test/e2e/ -v -timeout 20m

# Real containerlab, driven from a privileged container. Use this when sudo is
# not available to the caller. Needs docker API access only.
e2e-clab-container: clab-bin
	VPC_CLAB_CMD=$(CURDIR)/scripts/clab.sh $(GO) test -tags containerlab ./test/e2e/ -v -timeout 28m

# Download the containerlab binary used by scripts/clab.sh and
# e2e-clab-container.
CLAB_VERSION ?= 0.83.0
clab-bin:
	mkdir -p bin
	curl -sL -o /tmp/containerlab.tar.gz \
		https://github.com/srl-labs/containerlab/releases/download/v$(CLAB_VERSION)/containerlab_$(CLAB_VERSION)_linux_amd64.tar.gz
	tar xzf /tmp/containerlab.tar.gz -C bin containerlab
	chmod +x bin/containerlab

vet:
	$(GO) vet ./...
	$(GO) vet -tags containerlab ./test/e2e/

fmt:
	gofmt -w pkg cmd test

plan: build
	$(BIN) validate --spec $(SPEC)
	$(BIN) plan --spec $(SPEC) --node leaf1

lab-up: clab-bin
	./scripts/clab.sh deploy -t $(LAB)

lab-down:
	./scripts/clab.sh destroy -t $(LAB) --cleanup

clean:
	rm -rf bin

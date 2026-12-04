# SPDX-License-Identifier: AGPL-3.0-only
# Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

GO ?= go
GOWORK ?= $(abspath ../kaguya/go.work)
FUZZTIME ?= 10s
export GOWORK

.PHONY: test test-race vet fmt-check check fuzz bench

test:
	$(GO) test ./...

test-race:
	$(GO) test -race ./...

vet:
	$(GO) vet ./...

fmt-check:
	@test -z "$$(gofmt -l *.go)"

check: fmt-check vet test-race

fuzz:
	$(GO) test -run='^$$' -fuzz=FuzzAdBreakJSON -fuzztime=$(FUZZTIME) -parallel=4
	$(GO) test -run='^$$' -fuzz=FuzzRewriteMessage -fuzztime=$(FUZZTIME) -parallel=4
	$(GO) test -run='^$$' -fuzz=FuzzUMP -fuzztime=$(FUZZTIME) -parallel=4
	$(GO) test -run='^$$' -fuzz=FuzzOnesieEnvelope -fuzztime=$(FUZZTIME) -parallel=4

bench:
	$(GO) test -run='^$$' -bench=. -benchmem

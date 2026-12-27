# What CI runs, for a machine at hand. `make check` is what a change has to pass.

GO ?= go

.PHONY: check build test race lint docs replay generate clean

check: lint docs test replay ## everything that needs no special machine

build: ## the programs, in build/
	CGO_ENABLED=0 $(GO) build -trimpath -o build/ ./cmd/...

test: ## all tests, and the design checks
	$(GO) test ./...
	$(GO) vet -tags=architecture ./verification && $(GO) test -tags=architecture ./verification

race: ## the same with the race detector, which takes some minutes
	$(GO) test -race -short ./...

lint:
	test -z "$$(gofmt -l . | tee /dev/stderr)"
	$(GO) vet ./...
	$(GO) run honnef.co/go/tools/cmd/staticcheck@v0.8.2 ./...
	! command -v shellcheck >/dev/null || shellcheck -S warning scripts/*.sh

docs: ## links lead somewhere, and what is generated is what the code says
	$(GO) run ./scripts/links
	$(GO) run ./scripts/schema -check

replay: ## the history of the last release can be read
	./scripts/check-replay.sh

generate: ## docs/goal.schema.json and docs/goal-reference.md
	$(GO) run ./scripts/schema

clean:
	rm -rf build dist

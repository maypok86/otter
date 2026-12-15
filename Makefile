SHELL := /bin/bash

SCRIPTS := "./.github/workflows/scripts"

.PHONY: deps
deps: ## Install all the build and lint dependencies
	bash $(SCRIPTS)/deps.sh

.PHONY: fmt
fmt: ## Run format tools on all go files
	gci write --skip-vendor --skip-generated \
        -s standard -s default -s "prefix(github.com/maypok86/otter)" .
	gofumpt -l -w .

.PHONY: lint
lint: ## Run all the linters
	golangci-lint run -v ./...

.PHONY: test
test: test.unit ## Run all the tests

.PHONY: test.unit
test.unit: ## Run all unit tests
	bash $(SCRIPTS)/run-tests.sh

.PHONY: test.32-bit
test.32-bit: ## Run tests on 32-bit arch
	GOARCH=386 go test -v ./...

.PHONY: charts
charts: hit-ratio-charts perf-charts ## Regenerate every documentation SVG from the saved measurements

.PHONY: check-charts
check-charts: charts ## Check that the committed SVGs match the saved measurements
	git diff --exit-code HEAD -- docs/results

HIT_TRACES ?= zipf s3 ds1 p8 gli oltp scarab mixed

.PHONY: hit-ratio
hit-ratio: ## Run the hit ratio simulations and refresh the documentation charts
	set -e; cd benchmarks/simulator; \
	for trace in $(HIT_TRACES); do \
		go run ./cmd -config "configs/$$trace.toml"; \
	done
	$(MAKE) hit-ratio-charts

.PHONY: hit-ratio-charts
hit-ratio-charts: ## Rebuild the hit ratio charts and gap table without replaying traces
	cd benchmarks/simulator && go run ./cmd/summary results ../../docs/results/hit-ratio

.PHONY: perf-charts
perf-charts: ## Rebuild the throughput and memory charts from saved benchmark results
	cd benchmarks/throughput && go run ./cmd results/throughput.txt ../../docs/results/throughput
	cd benchmarks/memory && go run ./cmd results/memory.txt ../../docs/results/memory

.PHONY: cover
cover: test.unit ## Run all the tests and opens the coverage report
	go tool cover -html=coverage.txt

.PHONY: ci
ci: lint test ## Run all the tests and code checks

.PHONY: generate
generate: gennode fmt ## Generate files for the project

.PHONY: gennode
gennode: ## Generate nodes
	go run ./cmd/generator ./internal/generated/node

.PHONY: clean
clean: ## Remove temporary files
	@go clean
	@rm -rf bin/
	@rm -rf coverage.txt lint.txt
	@echo "SUCCESS!"

.PHONY: help
help:
	@grep -E '^[a-zA-Z_-]+:.*?## .*$$' $(MAKEFILE_LIST) | awk 'BEGIN {FS = ":.*?## "}; {printf "\033[36m%-30s\033[0m %s\n", $$1, $$2}'

.DEFAULT_GOAL:= help

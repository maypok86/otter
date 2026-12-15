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

HIT_TRACES ?= zipf s3 ds1 p8 gli oltp scarab mixed

.PHONY: hit-ratio
hit-ratio: ## Run the hit ratio simulations and refresh the documentation charts
	set -e; cd benchmarks/simulator; \
	for trace in $(HIT_TRACES); do \
		go run ./cmd -config "configs/$$trace.toml"; \
		if [[ $$trace == gli ]]; then trace=glimpse; fi; \
		cp "results/$$trace.svg" ../../docs/results/hit-ratio/; \
	done

.PHONY: perf-charts
perf-charts: ## Rebuild the throughput and memory charts from saved benchmark results
	set -e; for suite in throughput memory; do \
		(cd benchmarks/$$suite && go run ./cmd results/$$suite.txt); \
		cp benchmarks/$$suite/results/*.svg docs/results/$$suite/; \
	done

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

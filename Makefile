# Run "make" to list the targets.

# The cluster the end-to-end tests may use. They stop if another one is selected.
KUBE_CONTEXT ?= docker-desktop

# "local" builds the downscaler with your Go cache, which is faster. Leave it
# empty to build the release Dockerfile, as CI does.
E2E_IMAGE_BUILD ?= local

# Shows the test results as they come in. Go downloads it the first time.
GOTESTSUM ?= go run gotest.tools/gotestsum@v1.13.0

# Shows the test reports in a browser. npx downloads it the first time.
ALLURE ?= npx --yes allure@3.34.1

E2E_TIMEOUT ?= 75m

# How many groups of tests run at once: every kind of service, and every way to
# install the downscaler. A test then prints its steps when it ends. With 1 the
# tests run one by one, which is slower, but each step prints as it happens.
E2E_PROCS ?= 9

# More options for Ginkgo, such as --focus=Redis to run only the Redis tests.
GINKGO_FLAGS ?=

export E2E_IMAGE_BUILD

.DEFAULT_GOAL := help

# The end-to-end runs share one namespace, so never run two at once, even with -j.
.NOTPARALLEL:

.PHONY: help
help: ## List the targets
	@awk -F ':.*## ' '/^[a-z0-9-]+:.*## / {printf "  make %-15s %s\n", $$1, $$2}' $(MAKEFILE_LIST)

# check-cluster comes first, so a wrong cluster stops it before the other tests run.
.PHONY: all
all: check-cluster clear-reports build test lint test-chart test-e2e ## Build everything and run every test, on your local cluster too

.PHONY: build
build: ## Check that the downscaler and the webhook compile (no cluster needed)
	go build ./...

# Every kind of test saves its report in reports/, and "make report" shows them together.
.PHONY: test
test: ## Run the unit tests (no cluster needed)
	@mkdir -p reports
	$(GOTESTSUM) --junitfile reports/unit.xml -- -count=1 ./...

.PHONY: lint
lint: ## Run the Go linter, which also fixes what it can (no cluster needed)
	golangci-lint run ./...

.PHONY: test-chart
test-chart: ## Lint and test the Helm chart (no cluster needed, uses the helm-unittest plugin)
	@mkdir -p reports
	helm lint deployments/chart
	helm unittest deployments/chart --output-type JUnit --output-file "$(CURDIR)/reports/chart.xml"

.PHONY: test-e2e
test-e2e: check-cluster clear-e2e-reports test-e2e-single test-e2e-ha ## Run both end-to-end tests below, stopping if the first fails

.PHONY: test-e2e-single
test-e2e-single: ## End-to-end tests on your local cluster, with exactly one pod of each service

.PHONY: test-e2e-ha
test-e2e-ha: ## End-to-end tests on your local cluster, with three pods of each service, each on its own node

test-e2e-single: SETUP = single
test-e2e-ha: SETUP = ha

test-e2e-single test-e2e-ha: check-cluster
	@mkdir -p reports test/e2e/results/$(SETUP)
	@rm -f reports/e2e-$(SETUP).xml
	@echo "To stop, press Ctrl-C once and wait for the cleanup. If that is cut short, run: make clean-e2e"
	E2E_PROFILE=$(SETUP) E2E_RESULTS="$(CURDIR)/test/e2e/results/$(SETUP)" \
		go tool ginkgo -v --tags e2e --procs $(E2E_PROCS) --timeout $(E2E_TIMEOUT) \
		--poll-progress-after 3m --poll-progress-interval 1m \
		--output-dir "$(CURDIR)/reports" --junit-report e2e-$(SETUP).xml $(GINKGO_FLAGS) ./test/e2e

.PHONY: report
report: ## Show the last report of every kind of test in your browser (needs Node.js)
	$(ALLURE) open reports --host 127.0.0.1

.PHONY: report-page
report-page: ## Save that report as one web page, allure-report/index.html (needs Node.js)
	$(ALLURE) awesome reports --single-file --output allure-report

# When one kind of test fails, the ones after it never start. Their old reports
# have to go first, or they would look like part of this run.
.PHONY: clear-reports
clear-reports:
	@rm -f reports/*.xml

.PHONY: clear-e2e-reports
clear-e2e-reports:
	@rm -f reports/e2e-*.xml

# Only for after a run: it would remove the services from under a run in progress.
.PHONY: clean-e2e
clean-e2e: check-cluster ## Remove what a stopped end-to-end run left on your local cluster, but keep the operators
	E2E_CLEANUP_ONLY=1 go test -tags e2e -count=1 -v -timeout 30m ./test/e2e/...

.PHONY: check-cluster
check-cluster:
	@test "$$(kubectl config current-context)" = "$(KUBE_CONTEXT)" || \
		{ echo "Switch to your test cluster first: kubectl config use-context $(KUBE_CONTEXT)"; exit 1; }

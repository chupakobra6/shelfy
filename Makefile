SQLC_VERSION := v1.29.0
RESOLVE_RUNTIME_BASE_IMAGE := docker compose config --no-env-resolution --images runtime-base
E2E_TRIAGE := go run ./cmd/e2e-triage

.DEFAULT_GOAL := help

.PHONY: help setup prepare runtime-base runtime-base-rebuild ensure-runtime-base generate dev api worker-pipeline worker-scheduler migrate test lint fmt fmt-check tidy up down logs logs-all logs-db e2e-last-failure e2e-trace-logs benchmark-ingest benchmark-ingest-smoke benchmark-ingest-prod

help:
	@printf "Available commands:\n"
	@printf "  make setup            # download Go modules\n"
	@printf "  make tidy             # refresh go.mod and go.sum\n"
	@printf "  make runtime-base     # build the shared runtime image once if it is missing\n"
	@printf "  make runtime-base-rebuild # force-rebuild the shared runtime image\n"
	@printf "  make dev              # start the local Compose stack and wait for startup readiness\n"
	@printf "  make down             # stop local docker compose stack\n"
	@printf "  make logs             # follow app logs (telegram-api, pipeline-worker, scheduler-worker)\n"
	@printf "  make logs-db          # follow postgres logs only\n"
	@printf "  make e2e-last-failure # build a compact failure pack from the latest tool failure\n"
	@printf "  make e2e-trace-logs   # slice recent logs by TRACE_ID/UPDATE_ID/JOB_ID/SCENARIO_LABEL\n"
	@printf "  make benchmark-ingest # run the full public ingest benchmark corpus against local Ollama\n"
	@printf "  make benchmark-ingest-smoke # run a small benchmark smoke report with local artifacts copied\n"
	@printf "  make benchmark-ingest-prod # rebuild docker runtime image and run production-like public ingest benchmark\n"
	@printf "  make test             # go test ./...\n"
	@printf "  make lint             # fail on gofmt drift under cmd/ and internal/\n"
	@printf "  make generate         # regenerate sqlc code\n"
	@printf "  make api              # run telegram-api locally without docker\n"
	@printf "  make worker-pipeline  # run pipeline-worker locally without docker\n"
	@printf "  make worker-scheduler # run scheduler-worker locally without docker\n"
	@printf "  make migrate          # apply DB migrations\n"

prepare:
	docker compose config --quiet
	@mkdir -p tmp models

setup:
	go mod download

runtime-base: ensure-runtime-base

runtime-base-rebuild:
	@image="$$($(RESOLVE_RUNTIME_BASE_IMAGE))" && docker build -f Dockerfile.base -t "$$image" .

ensure-runtime-base:
	@image="$$($(RESOLVE_RUNTIME_BASE_IMAGE))" || exit $$?; \
	if docker image inspect "$$image" >/dev/null 2>&1; then \
		echo "reusing existing runtime base image $$image"; \
	else \
		echo "runtime base image $$image is missing; building it once"; \
		docker build -f Dockerfile.base -t "$$image" .; \
	fi

generate:
	go run github.com/sqlc-dev/sqlc/cmd/sqlc@$(SQLC_VERSION) generate

tidy:
	go mod tidy

fmt:
	gofmt -w ./cmd ./internal

api:
	go run ./cmd/telegram-api

worker-pipeline:
	go run ./cmd/pipeline-worker

worker-scheduler:
	go run ./cmd/scheduler-worker

migrate:
	go run ./cmd/migrate

test:
	go test ./...

fmt-check:
	@out="$$(gofmt -l ./cmd ./internal)" || exit $$?; \
	if [ -n "$$out" ]; then \
		echo "gofmt drift detected:"; \
		echo "$$out"; \
		exit 1; \
	fi

lint: fmt-check

dev: prepare
	$(MAKE) ensure-runtime-base
	docker compose up --build --wait --wait-timeout 60

up: ensure-runtime-base
	docker compose up --build

down:
	docker compose down

logs:
	docker compose logs --tail=200 -f telegram-api pipeline-worker scheduler-worker

logs-all:
	docker compose logs --tail=200 -f

logs-db:
	docker compose logs --tail=200 -f postgres

e2e-last-failure:
	TOOL_ROOT="$(TOOL_ROOT)" PACK_ROOT="$(PACK_ROOT)" MAX_LINES_PER_SERVICE="$(MAX_LINES_PER_SERVICE)" $(E2E_TRIAGE) last-failure-pack

e2e-trace-logs:
	TOOL_ROOT="$(TOOL_ROOT)" MAX_LINES="$(MAX_LINES)" $(E2E_TRIAGE) trace-logs $(if $(TRACE_ID),--trace-id $(TRACE_ID),) $(if $(UPDATE_ID),--update-id $(UPDATE_ID),) $(if $(JOB_ID),--job-id $(JOB_ID),) $(if $(SCENARIO_LABEL),--scenario-label $(SCENARIO_LABEL),) $(if $(SERVICE),--service $(SERVICE),) $(if $(SINCE),--since $(SINCE),) $(if $(UNTIL),--until $(UNTIL),)

benchmark-ingest:
	go run ./cmd/ingest-benchmark $(ARGS)

benchmark-ingest-smoke:
	go run ./cmd/ingest-benchmark -limit 1 -emit-report $(ARGS)

benchmark-ingest-prod: ensure-runtime-base
	@image="$$($(RESOLVE_RUNTIME_BASE_IMAGE))" && \
	docker build --build-arg "SHELFY_RUNTIME_BASE_IMAGE=$$image" -t shelfy-pipeline-worker:latest . && \
	go run ./cmd/ingest-benchmark -runtime-base-image "$$image" -pipeline-worker-image shelfy-pipeline-worker:latest $(ARGS)

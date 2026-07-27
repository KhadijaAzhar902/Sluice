.PHONY: test test-gateway test-control lint up down e2e bench

test: test-gateway test-control

test-gateway:
	cd gateway && go vet ./... && go test ./...

test-control:
	cd control && .venv/bin/ruff check src tests migrations && .venv/bin/mypy src && .venv/bin/pytest -q

lint:
	cd gateway && test -z "$$(gofmt -l .)"
	cd control && .venv/bin/ruff format --check src tests migrations

up:
	docker compose up -d --build

down:
	docker compose down

e2e:
	python scripts/e2e.py

# Load test: make bench KEY=sk-sluice-... [C=200] [D=30s] [MODEL=mock]
bench:
	docker compose run --rm --entrypoint /usr/local/bin/loadgen mock -url http://gateway:8080 -key $(KEY) -model $(or $(MODEL),mock) -c $(or $(C),200) -d $(or $(D),30s)

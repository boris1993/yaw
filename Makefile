.PHONY: check static test-race coverage test-integration verify test-e2e

check: static
	YAW_DOCKER_TEST_CONTEXT= go test ./...

static:
	@files=$$(gofmt -l cmd/yaw tools/branchcov) || exit 1; \
	if [ -n "$$files" ]; then printf 'Run gofmt on:\n%s\n' "$$files" >&2; exit 1; fi
	go mod verify
	go vet ./...

test-race:
	YAW_DOCKER_TEST_CONTEXT= go test -race -count=1 -coverprofile=coverage.txt ./...

coverage:
	go run ./tools/branchcov/main.go

test-integration:
	@set -eu; \
	: "$${YAW_DOCKER_TEST_CONTEXT:?Set YAW_DOCKER_TEST_CONTEXT to a local Docker context}"; \
	log=$$(mktemp); trap 'rm -f "$$log"' EXIT; \
	status=0; go test -count=1 -run '^TestDocker' -v ./cmd/yaw >"$$log" 2>&1 || status=$$?; \
	cat "$$log"; test "$$status" -eq 0; \
	grep -q '^--- PASS: TestDockerReplacementPreservesDataAndPublishedPort ' "$$log" && \
	! grep -Eq '^[[:space:]]*--- SKIP: TestDocker' "$$log" || \
	{ echo "Docker integration tests missing or skipped" >&2; exit 1; }

verify: static test-race coverage
	$(MAKE) test-integration

test-e2e:
	bash tools/e2e/run.sh

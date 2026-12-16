GO ?= $(if $(wildcard .tools/go/bin/go),$(CURDIR)/.tools/go/bin/go,go)
BINDIR ?= $(HOME)/.local/bin
PYTHON ?= python3
PROGRAM = ./cmd/whatscli
BINARY = bin/whatscli
GOFLAGS ?= -mod=readonly
SQLITE_CFLAGS = -O3 -DNDEBUG -DSQLITE_DEFAULT_MEMSTATUS=0 -DSQLITE_OMIT_PROGRESS_CALLBACK -DSQLITE_OMIT_SHARED_CACHE -DSQLITE_DQS=0

.PHONY: build run demo install test race vet check verify smoke bench bench-cli audit

build:
	@mkdir -p bin
	CGO_ENABLED=1 CGO_CFLAGS="$(CGO_CFLAGS) $(SQLITE_CFLAGS)" "$(GO)" build $(GOFLAGS) -trimpath -ldflags="-s -w" -o $(BINARY) $(PROGRAM)

run: build
	@./$(BINARY)

demo: build
	@./$(BINARY) --demo

install: build
	install -d "$(DESTDIR)$(BINDIR)"
	install -m 0755 $(BINARY) "$(DESTDIR)$(BINDIR)/whatscli"

test:
	"$(GO)" test $(GOFLAGS) ./...

race:
	"$(GO)" test $(GOFLAGS) -race -shuffle=on -count=1 ./...

vet:
	"$(GO)" vet $(GOFLAGS) ./...

verify:
	"$(GO)" mod verify
	"$(GO)" mod tidy -diff
	"$(PYTHON)" -B scripts/test_release_version.py

smoke: build
	"$(PYTHON)" scripts/smoke.py ./$(BINARY)
	"$(PYTHON)" -B scripts/smoke_tui.py ./$(BINARY)

check: verify vet race smoke

bench:
	"$(GO)" test $(GOFLAGS) -run '^$$' -bench=. -benchmem -benchtime=1s ./internal/store ./internal/tui ./internal/wa

audit:
	"$(GO)" run golang.org/x/vuln/cmd/govulncheck@v1.11.0 ./...

bench-cli: build
	"$(PYTHON)" -B scripts/bench_cli.py ./$(BINARY)

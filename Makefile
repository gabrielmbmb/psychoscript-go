WASM := internal/wasm/psychoscript.wasm
WASMGZ := $(WASM).gz

.PHONY: wasm wasm-gz verify test lint rust race bench fuzz consumer

wasm:
	# Normalize standard library paths whether or not rust-src is installed.
	cd internal/bridge && \
		host="$$(rustc -vV | awk '/^host:/ {print $$2}')" && \
		if [ "$$host" != x86_64-unknown-linux-gnu ]; then \
			echo "Building on $$host for local testing. Use Linux x86-64 for release artifacts (see docs/wasm.md)." >&2; \
		fi && \
		src="$$(rustc --print sysroot)/lib/rustlib/src/rust" && \
		rev="$$(rustc -vV | awk '/^commit-hash:/ {print $$2}')" && \
		RUSTFLAGS="-C link-arg=-zstack-size=2097152 -C link-arg=--export=__stack_pointer \
			--remap-path-prefix=$${CARGO_HOME:-$$HOME/.cargo}=/cargo \
			--remap-path-prefix=$$PWD=/bridge \
			--remap-path-prefix=$$src=/rustc/$$rev" \
		cargo build --locked --release --target wasm32-wasip1
	install -m 644 internal/bridge/target/wasm32-wasip1/release/ps_bridge.wasm $(WASM)
	shasum -a 256 $(WASM) > $(WASM).sha256
	gzip -9 -n -c $(WASM) > $(WASMGZ)

wasm-gz:
	gzip -9 -n -c $(WASM) > $(WASMGZ)

verify:
	shasum -a 256 -c $(WASM).sha256
	gzip -dc $(WASMGZ) | cmp - $(WASM)
	CGO_ENABLED=0 go test -run '^TestReactor$$' -v ./internal/wasm

test:
	CGO_ENABLED=0 go test ./...

lint:
	golangci-lint run ./...

consumer:
	@set -eu; \
	export GOWORK=off; \
	root=$$(pwd); dir=$$(mktemp -d); \
	trap 'rm -rf "$$dir"' EXIT; \
	awk '/^```go$$/ { code=1; next } code && /^```$$/ { exit } code' README.md > "$$dir/main.go"; \
	cd "$$dir"; \
	go mod init test.local/consumer; \
	go mod edit -replace "github.com/gabrielmbmb/psychoscript-go=$$root"; \
	go mod tidy; \
	CGO_ENABLED=0 GOPROXY=off go build -o consumer .; \
	output=$$(env -i ./consumer); \
	test "$$output" = 42

fuzz:
	CGO_ENABLED=0 go test -run '^$$' -fuzz '^FuzzDecode$$' -fuzztime=10s ./internal/wasm
	CGO_ENABLED=0 go test -run '^$$' -fuzz '^FuzzHostResult$$' -fuzztime=10s ./internal/wasm

rust:
	cd internal/bridge && cargo fmt --check && cargo clippy --locked --target wasm32-wasip1 -- -D warnings && cargo test --locked

race:
	CGO_ENABLED=1 go test -race ./...

bench:
	CGO_ENABLED=0 go test -run '^$$' -bench . -benchmem -benchtime=500ms -count=3 . ./internal/wasm

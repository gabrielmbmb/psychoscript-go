# Experiment: fresh-module function tables

**Not part of the build.** The library uses unmodified wazero as pinned in [go.mod](../../go.mod). This [experimental patch](wazero-function-tables.patch) is for benchmarking, not installation. It modifies wazero (Copyright 2020–2023 wazero authors; see the upstream [license](https://github.com/tetratelabs/wazero/blob/main/LICENSE) and [notice](https://github.com/tetratelabs/wazero/blob/main/NOTICE)).

In the 4 MiB stack reactor's isolated instantiation profile, `FunctionInstanceReference` accounted for 46% of allocated bytes and `evaluateConstExpr` for 17%. The profiled module had 847 function table slots. The embedded reactor has 851, with 850 initialized references. This prototype:

1. Directly resolves **already validated** single `ref.func` initializers for active and passive elements. It checks the opcode, exact LEB length and end marker. Other expressions still use the evaluator. Imported function resolution is unchanged.
2. Stores wazevo's local function instances in stable pages of 1, 4, 16, 64 and then 128 entries per page. Raw table references must remain valid even when more pages are allocated. The module engine keeps typed Go references to every full page and never appends beyond the current page's capacity. Pages are local to one instance, never reset or shared.

The first prototype used the existing 128-entry pool. For one local function, it increased allocations from 7,116 to 10,295 B/op. The new small-first strategy measured 7,108 B/op. The patch includes a real indirect-call test after forced GC across 1,025 entries, an active/passive element test (including multibyte and padded LEBs, globals and null), and a module instantiation benchmark. The Go, WASM and engine tests below passed locally on macOS/arm64. Reference lifetime across modules, other architectures, the growth policy and compatibility with current upstream still require review. No upstream submission has been made. Before proposing the change, rebase on current wazero, repeat the benchmarks and follow [its contribution guidelines](https://github.com/tetratelabs/wazero/blob/main/CONTRIBUTING.md), including the contributor's own DCO sign-off.

## Reproduce from the project root

Use a disposable copy and alternate module file. Don't edit the module cache, vendor a fork or put a local replace in `go.mod`.

```sh
set -eu
d=$(mktemp -d)
export CGO_ENABLED=0
src=$(go list -m -f '{{.Dir}}' github.com/tetratelabs/wazero)
cp -R "$src" "$d/wazero"
chmod -R u+w "$d/wazero"
git -C "$d/wazero" apply "$PWD/docs/experiments/wazero-function-tables.patch"
cp go.mod "$d/experiment.mod"
cp go.sum "$d/experiment.sum"
go mod edit -modfile="$d/experiment.mod" -replace="github.com/tetratelabs/wazero=$d/wazero"
(cd "$d/wazero" && go test ./internal/wasm ./internal/engine/wazevo \
  ./internal/integration_test/engine ./internal/integration_test/spectest/...)
go test -modfile="$d/experiment.mod" ./...
(cd "$d/wazero" && go test -run '^$' -bench '^BenchmarkInstantiateFunctionTable$' \
  -benchmem -benchtime=200ms -count=3 ./internal/engine/wazevo)
for pkg in ./internal/wasm .; do
  go test -c -o "$d/official" "$pkg"
  go test -modfile="$d/experiment.mod" -c -o "$d/patched" "$pkg"
  for name in official patched patched official official patched; do
    echo "$name"
    "$d/$name" -test.run '^$' -test.bench 'Benchmark(Instantiate|Execute)$' \
      -test.benchmem -test.benchtime=500ms
  done
done
```

## Results

The microbenchmark instantiates and closes a compiled module with one active function table. To compare with stock, copy just the patch's new `function_table_test.go` into another writable copy of the same upstream release. Three samples of 200 ms per table size, median shown.

| Table entries | Official → patched µs/op | Go B/op | Allocations/op |
| ---: | ---: | ---: | ---: |
| 0 | 7.69 → 7.95 | 7,052 → 7,068 | 21 → 21 |
| 1 | 7.84 → 7.90 | 7,116 → 7,108 | 27 → 24 |
| 8 | 8.52 → 7.89 | 7,565 → 7,717 | 51 → 28 |
| 128 | 13.53 → 9.50 | 15,378 → 13,769 | 415 → 31 |
| 846 | 43.40 → 16.73 | 65,253 → 36,120 | 2,572 → 38 |
| 4,096 | 183.58 → 49.27 | 358,643 → 146,269 | 12,327 → 65 |

The following measurements use the embedded reactor on an Apple M4 Pro with 12 logical CPUs. Each result is the median of three fresh processes per build. These gains **require the patch**; see [production results](../wasm.md#measurements) separately.

| Workload | Official → patched µs/op | Go B/op | Allocations/op |
| --- | ---: | ---: | ---: |
| Instantiate + close | 58.43 → 37.62 | 72,996 → 43,719 | 2,591 → 45 |
| Arithmetic | 140.70 → 118.42 | 101,764 → 72,444 | 2,612 → 66 |
| Callback | 161.34 → 139.04 | 97,174 → 67,855 | 2,623 → 77 |
| 100 sequential callbacks | 1,029.23 → 1,026.11 | 129,876 → 100,516 | 3,218 → 671 |
| Fan-out 32 | 431.66 → 408.82 | 106,781 → 77,434 | 2,741 → 195 |
| Concurrent arithmetic (throughput) | 36.45 → 30.14 | 101,737 → 72,418 | 2,612 → 66 |

The allocation reduction is large but mostly fixed per instance. It does not remove repeated JS↔Go transitions or interpreter execution time.

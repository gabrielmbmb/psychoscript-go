# psychoscript-go

Go bindings for [PsychoScript v0.21.0](https://github.com/anomalyco/psychoscript/releases/tag/v0.21.0), using the [vendored Rust interpreter](internal/bridge/upstream/psychoscript/VENDORED.md) (crate `psychoscript` 0.10.3). The library embeds `psychoscript` as WebAssembly and runs it in-process with [wazero](https://github.com/tetratelabs/wazero). Your Go binary runs offline without CGO, Rust or Node.js.

## Install

```sh
go get github.com/gabrielmbmb/psychoscript-go
```

## Quickstart

Pass a JavaScript function body to `Execute`. JavaScript can call only the Go functions you expose through globals. A `ps.Function` takes at most one JSON argument and returns a promise. A `ps.Namespace` groups functions and nested namespaces into a JavaScript object. There is no implicit `host` global.

```go
package main

import (
    "context"
    "encoding/json"
    "fmt"

    ps "github.com/gabrielmbmb/psychoscript-go"
)

func main() {
    ctx := context.Background()
    rt, err := ps.New(ctx, ps.Config{})
    if err != nil {
        panic(err)
    }
    defer rt.Close(ctx)

    globals := ps.Globals{
        "tools": ps.Namespace{
            "double": func(_ context.Context, _ ps.Call, arg json.RawMessage) (json.RawMessage, error) {
                var n int
                if err := json.Unmarshal(arg, &n); err != nil {
                    return nil, err
                }
                return json.Marshal(n * 2)
            },
        },
    }

    result, err := rt.Execute(ctx, `return await tools.double(21)`, ps.ExecuteOptions{
        RunOptions: ps.RunOptions{Globals: globals},
    })
    if err != nil {
        panic(err)
    }
    fmt.Println(string(result.Value)) // 42
}
```

Reuse the runtime across calls. Each execution gets fresh JavaScript state and no direct access to the filesystem, network or environment. [Resource limits](docs/usage.md#limits) apply by default. The embedded interpreter is gzip-compressed and decompressed once per process; see [binary size](docs/wasm.md#consumer-binary-size) for build flags and measurements.

Scripts can also be compiled once, run as one-shot resumable [Programs](docs/usage.md#resumable-programs), suspended to an opaque snapshot, and resumed later in the same or another process built with the same WASM artifact. Host callbacks can be idempotent or durable across suspension.

[Go API and limits](docs/usage.md) · [Build and benchmarks](docs/wasm.md) · [WASM ABI](docs/abi.md)

## License

[MIT](LICENSE). [psychoscript](https://github.com/anomalyco/psychoscript) and other dependencies retain their own licenses. Include the applicable [third-party notices](internal/wasm/THIRD_PARTY_NOTICES.txt) when distributing your binary.

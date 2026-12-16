# Using psychoscript-go

This Go library embeds the original [psychoscript](https://github.com/anomalyco/psychoscript) interpreter. See the [quickstart](../README.md#quickstart) for a complete example.

## Using the Go API

Import `github.com/gabrielmbmb/psychoscript-go` as `ps`. Pass a `ps.Globals` map to `Execute`. Each entry is a `ps.Function` or a `ps.Namespace`; namespaces may contain functions and nested namespaces and are exposed as JavaScript objects. Top-level functions are global functions, and namespace members are methods such as `tools.read(...)`. Every function takes at most one JSON argument and returns a promise. Pass `nil` if the program needs no host globals.

```go
rt, err := ps.New(ctx, ps.Config{})
if err != nil { return err }

globals := ps.Globals{
    "double": func(_ context.Context, arg json.RawMessage) (json.RawMessage, error) {
        var in struct{ N int `json:"n"` }
        if err := json.Unmarshal(arg, &in); err != nil { return nil, err }
        return json.Marshal(in.N * 2)
    },
}
result, runErr := rt.Execute(ctx, `return await double({n: 21})`, globals)
if err := errors.Join(runErr, rt.Close(context.Background())); err != nil { return err }
fmt.Println(string(result.Value)) // 42
```

Reuse `Runtime`: `New` compiles or loads the WASM and initializes the standard JS built-ins once. Each execution gets a fresh module, independent built-ins and a new VM. `Runtime.Execute` does not cache source or execution state. Concurrent calls are supported. `Close` cancels active and queued runs, waits for instance owners, then closes wazero. Concurrent closes share one shutdown. The context passed to `Close` limits the wait; cleanup continues if it expires. New compilations and executions fail with `ps.ErrClosed`.

For faster startup on multicore machines, try `ps.Config{CompileWorkers: 4}`. Parallel compilation uses more peak memory during `New`, so the default is one worker. This setting does not affect execution concurrency or warm speed. See the [startup measurements](wasm.md#measurements).

### Faster startup across process restarts

Disk caching is **off by default**. For a CLI or frequently restarted service, opt in with a dedicated directory under a trusted, private application cache. For example, with `os` and `path/filepath`:

```go
base, err := os.UserCacheDir()
if err != nil { return err }
rt, err := ps.New(ctx, ps.Config{
    CompilationCacheDir: filepath.Join(base, "my-app", "psychoscript"),
})
if err != nil { return err }
defer rt.Close(context.Background())
```

The first start compiles and writes the interpreter. Later processes can reuse it. On an M4 Pro, median `New` time fell from 1.29 s to 45 ms on a hit, with a 22 MiB cache file. This speeds up startup, not individual executions. No JS source, compiled JS programs, callbacks or VM state go to disk. The guest has no access to the directory.

**Treat the cache like your executable.** Anyone who can replace its files can execute native code in your process. Protect the entire path, including parent directories. Never accept a cache path from untrusted input or restore cache files from an untrusted source. `New` creates missing directories and reports cache errors; `Close` releases runtime resources but leaves files for reuse. See [measurements, permissions and cleanup](wasm.md#persistent-wasm-compilation-cache).

### Compile once, run many times

For repeated scripts, call `Compile` on an open runtime and retain the returned `*ps.Program`. It parses and compiles the program body **without executing it**. Each call to `Program.Execute` gets its own host globals, limits, clocks, randomness and JS state. Concurrent calls are supported.

```go
program, err := rt.Compile(ctx, `return await double({n: 21})`)
if err != nil { return err }
for range 3 {
    result, err := program.Execute(ctx, globals)
    if err != nil { return err }
    fmt.Println(string(result.Value)) // 42
}
```

A program works only with its original runtime. It retains source and compiler data, not a live instance or any callback. Drop references to reclaim it; there is no implicit cache or separate program shutdown. Closing the runtime prevents future execution but does not free images still referenced by your code. If you cache programs, bound both their count and total `program.SizeBytes()`. Keep source confidentiality in mind.

Use `Runtime.Execute` for one-off scripts. For repeated use, a program normally stores only changes relative to the runtime's shared built-ins. In [local measurements](wasm.md#reusable-programs), the arithmetic program stored 3,968 bytes. The 32 KiB source benchmark stored 1.21 MiB and ran in about 247 µs instead of 7.09 ms. Scripts that spend most of their time in JS loops or Go callbacks may see much smaller gains.

## Host functions and trust

- `Globals` and `Namespace` are case-sensitive maps. Names must be ASCII identifiers (1–128 bytes); keywords, `then`, prototype names, nil functions and empty namespaces are rejected. Namespaces may nest up to 32 levels, and at most 1,024 functions may be registered in one call. A plain Go function with the `Function` signature may be used directly as a map value. The registry is copied at run start; don't write to the maps during the copy.
- Calls take zero or one JSON argument and return a promise. A call with no arguments supplies `null`; calling with more than one argument or an explicit top-level `undefined` rejects. Each dispatch checks the run's authorization and budgets. Check caller authorization, argument schema, side effects and any finer policy in the callback on **every** call. Handlers run concurrently. No shell, filesystem, network, environment or application secrets are provided by default. Upstream `require` cannot load Node modules. The library does not log source or payloads; returned logs and diagnostics can contain both.
- Handlers must observe `ctx.Done()` and transfer ownership of returned bytes. Returning a `HostError` (value or pointer, optionally wrapped) rejects the promise with a catchable error carrying its message. Other Go errors, panics and malformed JSON replies become a catchable `host function failed` rejection, without exception details. Budget failures are terminal. Do not rely on unawaited calls running. Early return, cancellation and `Promise.race` discard outstanding replies and cancel handlers, not their already performed side effects. Go cannot forcibly stop callbacks: a non-cooperative handler retains a global slot until it exits, even after `Execute` returns. Don't make handlers depend on work queued behind the same capacity limit.
- `Result.Value` is JSON, `Logs` contains bounded console lines, `Stats` counts owner exchanges, received calls and host call payload bytes. `e, ok := errors.AsType[*ps.Error](err)` gives access to `e.Kind`: `Compile`, `JavaScript`, `HostFailure`, `Budget`, `Canceled`, `Protocol` and `Trap`. `Code`, `Line`, `Column` carry upstream diagnostics when present. `errors.Is` recognizes `context.Canceled` and `context.DeadlineExceeded`. Missing methods give JS errors, not permission to dispatch.

### Value semantics

`undefined` as the final result becomes `null`; undefined object fields disappear and array entries become `null`. A top-level `undefined` argument to a host function is rejected; a call with no arguments supplies `null`. Nonfinite JS numbers become `null`. BigInt and cyclic values cannot cross as JSON. Use strings for opaque IDs and integers outside ±(2⁵³−1): numbers follow JS binary64 rounding. Host replies must contain one UTF-8 JSON value with unique object keys, finite representable numbers and paired Unicode escapes. A nil reply fails; return `json.RawMessage("null")` for a successful JSON null. Guest strings with lone surrogates are converted lossily by upstream. Object key order uses `preserve-order`.

This is psychoscript's JavaScript subset, not Node or a browser. The `locale` feature is off: upstream fallback formatting uses UTC ISO dates, ordinary number strings and comparison by NFC-normalized UTF-16 units, not CLDR locale data. Each execution is independent; the library does not support TypeScript, persistent sessions or snapshots.

## Limits

Zero config fields select defaults. An earlier caller deadline always wins. The wall timeout applies separately to each `Compile` or `Execute`, including admission and all work in that call. It does not limit `New`.

| Config field | Default | Scope |
| --- | ---: | --- |
| `Timeout` | 5 s | wall time per compilation or execution |
| `CompilationCacheDir` | empty (off) | trusted directory for the compiled WASM interpreter |
| `CompileWorkers` | 1 | workers during WASM compilation on a miss or with caching off (max 16) |
| `MemoryPages` | 2,048 (128 MiB) | WASM linear memory per instance |
| `HeapBytes` | 32 MiB | psychoscript modeled reachable heap |
| `Steps` | 5,000,000 | upstream steps across polls, not WASM instructions |
| `SourceBytes` | 64 KiB | UTF-8 source |
| `OutputBytes` | 512 KiB | final JSON |
| `LogBytes` | 64 KiB | retained log text; see `Stats.LogsTruncated` |
| `Depth` | 32 | crossing values, configurable to 64 |
| `HostBytes` | 8 MiB | cumulative JSON arguments and replies |
| `MaxCalls` / `MaxPending` | 64 / 64 | total / queued plus active calls per execution |
| `MaxParallel` | 8 | Go handlers across the runtime |
| `MaxConcurrent` | 4 | concurrent JS compilations and executions combined |

Each runtime can keep up to four cleared WASM backing buffers, at most 8 MiB each, until reuse or shutdown. Only the bytes are recycled. The current reactor starts at 44 pages and needs 47 after built-in initialization, before running user code. Allow additional pages for compilation, the heap and data exchange. An insufficient limit may fail during `New`.

Every complete ABI frame is limited to 1 MiB, including escaping, envelope and batched calls. Model heap, transient compiler/bridge allocations, linear memory and process RSS are different. WASM out-of-memory may trap before an interpreter budget fires. These are not process-wide RSS limits or bounds on allocations inside your handlers. Use additional process isolation if your threat model requires it.

# Using psychoscript-go

This Go library embeds the original [psychoscript](https://github.com/anomalyco/psychoscript) interpreter. See the [quickstart](../README.md#quickstart) for a complete example.

## One-shot execution

`Runtime.Execute` runs a source program to completion:

```go
rt, err := ps.New(ctx, ps.Config{})
if err != nil { return err }

globals := ps.Globals{
    "double": func(_ context.Context, _ ps.Call, arg json.RawMessage) (json.RawMessage, error) {
        var in struct{ N int `json:"n"` }
        if err := json.Unmarshal(arg, &in); err != nil { return nil, err }
        return json.Marshal(in.N * 2)
    },
}
result, err := rt.Execute(ctx, `return await double({n: 21})`, ps.ExecuteOptions{
    RunOptions: ps.RunOptions{Globals: globals},
})
if err != nil { return err }
fmt.Println(string(result.Value)) // 42
```

`Config` controls compilation caching, memory and resource limits. Reuse a `Runtime` across calls: concurrent executions are supported, and each gets a fresh WASM instance and JavaScript state.

### Compile once, run many times

`Runtime.Compile` eagerly compiles a source program into an immutable `*Script`:

```go
script, err := rt.Compile(ctx, `return await double({n: 21})`, ps.CompileOptions{})
if err != nil { return err }
for range 3 {
    result, err := script.Execute(ctx, ps.ExecuteOptions{
        RunOptions: ps.RunOptions{Globals: globals},
    })
    if err != nil { return err }
    fmt.Println(string(result.Value)) // 42
}
```

`CompileOptions{TypeScript: true}` enables erasable TypeScript syntax. `Script.Program` creates a resumable one-run program from the compiled script.

### Faster startup across process restarts

Disk caching is **off by default**. `Config.CompilationCacheDir` opts into wazero's native-code cache:

```go
base, err := os.UserCacheDir()
if err != nil { return err }
rt, err := ps.New(ctx, ps.Config{
    CompilationCacheDir: filepath.Join(base, "my-app", "psychoscript"),
})
```

The cache stores compiled interpreter code only: no JavaScript source, program bytecode, callbacks or VM state. Treat the cache like an executable; use a trusted private directory. `New` reports cache errors instead of silently ignoring them.

### Binary size

The library embeds a gzip-compressed copy of the interpreter (about 1.9 MiB instead of 6.1 MiB) and decompresses it once per process on the first `New`. Decompression takes about 20 ms and one 6.1 MiB heap buffer; later runtimes and executions in the same process reuse it. Build your application with `-trimpath -ldflags="-s -w"` to drop DWARF and symbol tables, which saves several more MiB. [Consumer binary size](wasm.md#consumer-binary-size) lists measurements and the alternatives that were tested.

## Resumable programs

`Runtime.Program` returns a lazy one-run `*Program`:

```go
program := rt.Program(source, ps.ProgramOptions{})
```

`ProgramOptions` supports `TypeScript`, outer-scope JSON `Bindings`, and a `RunID` used in host call keys (empty uses the execution id).

Run the program in one goroutine and suspend it from another:

```go
type runResult struct {
    outcome ps.Outcome
    err     error
}
done := make(chan runResult, 1)
go func() {
    outcome, err := program.Run(ctx, ps.RunOptions{Globals: globals})
    done <- runResult{outcome, err}
}()

outcome, err := program.Suspend(ctx, ps.SuspendOptions{})
var suspendErr *ps.SuspendError
if errors.As(err, &suspendErr) {
    // Suspension was refused; the run is still running.
    // suspendErr.Running lists the calls that blocked it.
    _ = suspendErr
    outcome = (<-done).outcome
} else if err != nil {
    return err
}
```

### Outcome and lifecycle

- `Program.Run` and `Program.Suspend` both return `(Outcome, error)`.
- When no error is returned, `Outcome` has exactly one non-nil field:
  - `Result *Result` when the run completed or failed.
  - `Suspended *Suspended` when it was snapshotted; `State` is an opaque `Snapshot` (`[]byte`).
- A suspended run is returned by both `Run` and `Suspend`.
- `Program.Suspend` before `Run` waits for `Run` to start (bounded by its context).
- `Program.Suspend` after the run ended returns its final outcome.
- `Program.Run` is one-shot; running it twice returns an error.
- A refused suspend returns `*ps.SuspendError` and leaves the run running. `SuspendError.Running` contains `{Key, Path}` entries for blocking calls.
- `SuspendOptions.MaxBytes` caps serialized snapshot size. Zero uses the bridge maximum of 349,525 bytes, chosen so the JSON state fits one 1 MiB ABI frame after string encoding; a larger snapshot returns `*SuspendError` and leaves the run running.
- Cancelling `Run`'s context aborts the run. Cancelling `Suspend`'s context before the request is sent abandons the wait while the run continues.

Resume in a fresh runtime, possibly another process, built from the same WASM artifact:

```go
resumed := rt2.Resume(outcome.Suspended.State)
final, err := resumed.Run(ctx, ps.RunOptions{Globals: globals})
```

- `Snapshot` bytes are opaque, build-pinned JSON. They are validated when the resumed `Run` starts. Before upgrading the interpreter, finish suspended runs or keep the old build available to resume them.
- Invalid, truncated, cross-build, or mismatched-globals snapshots return `*ps.SnapshotError`.
- Snapshot limits and consumed active time are restored from the snapshot.
- The same host-globals shape must be provided on resume. Pending durable calls must still resolve to a `DurableFunction` at the same path.
- A snapshot may be resumed in a new `Runtime` and process; do not edit the bytes.

## Host functions and namespaces

`Globals` maps JavaScript global names to `Function`, `IdempotentFunction`, `DurableFunction`, or a nested `Namespace`. Names must be ASCII identifiers (1–128 bytes); keywords, `then`, prototype names, nil callbacks, and empty namespaces are rejected. Namespaces may nest up to 32 levels, and at most 1,024 callbacks may be registered per run.

A plain Go function with the `Function` signature may also be used directly as a map value:

```go
type Function func(ctx context.Context, call Call, args json.RawMessage) (json.RawMessage, error)
```

Arguments cross as a single JSON value: no arguments supplies `null`; more than one argument or explicit top-level `undefined` rejects the call. Callbacks run concurrently and must honor `ctx` cancellation and transfer ownership of returned bytes.

### Call metadata and errors

`Call` provides `Key`, stable across suspend/resume for the same host call, and `Suspending()` which reports whether the run is being suspended.

Returning a `HostError` rejects the promise with visible fields:

```go
return nil, ps.HostError{
    Kind:        "Denied",
    Message:     "permission denied",
    Suggestions: []string{"try read"},
}
```

A returned `HostError` value or pointer (optionally wrapped) carries `Kind`/`Message`/`Suggestions`; other Go errors, panics, and malformed JSON replies become the generic `host function failed` rejection without private details.

### Idempotent functions

```go
type IdempotentFunction struct {
    Invoke     Function
    Idempotent func(args json.RawMessage) bool
}
```

When `Idempotent` reports true for a call's arguments, `Suspend` may snapshot the run while `Invoke` is pending. On resume, `Invoke` runs again with the same `Call.Key` and arguments. When the predicate returns false, suspension is refused with `*SuspendError` while that call is active. The predicate must be synchronous, fast, pure, and must not mutate `args`.

### Durable functions

```go
type DurableFunction struct {
    Start  Function
    Wait   func(ctx context.Context, call DurableCall, state json.RawMessage) (json.RawMessage, error)
    Cancel func(ctx context.Context, call DurableCall, state json.RawMessage) error
}
```

- `Start` runs once per call and returns JSON state stored in the snapshot.
- `Wait` runs after `Start` and again after resume to obtain the result; `DurableCall` carries `Call` metadata and `Args`.
- `Cancel` is intended to run when a run ends without consuming a started durable call result. The current WASM bridge drops pending cancellation work because upstream cannot block waiting for host I/O on wasm32.
- Pending durable calls allow suspension after `Start` returns.

## Runtime hygiene and failures

- `Result.Value` is JSON, `Result.Logs` holds bounded console lines, and `Result.Stats` counts exchanges, host calls, traffic bytes and log truncation.
- `*ps.Error` classifies compile, JavaScript, host, budget, canceled, protocol and trap failures, with `Code`, `Line`, and `Column` when reported.
- Host callbacks and panics are recovered; budget failures are terminal. Early return, cancellation, suspension, and `Promise.race` discard unawaited replies and cancel handlers, not side effects already performed.
- A non-cooperative Go handler retains its host slot until it returns even after `Execute` returns. Use additional process isolation if your threat model requires bounding handler CPU/allocations.
- `Runtime.Close` cancels active and queued compilations and executions and closes wazero; it waits for instance owners, not uncooperative handlers. `Close` is repeatable.

## Limits

Zero config fields use defaults. An earlier caller deadline always wins. The wall timeout applies separately to each `Compile`, `Script.Execute`, `Program.Run`/`Resume`, including admission and host calls.

| Config field | Default | Scope |
| --- | ---: | --- |
| `Timeout` | 5 s | wall time per compilation or execution |
| `CompilationCacheDir` | empty (off) | trusted native-code cache directory |
| `CompileWorkers` | 1 | parallel WASM compiler workers (max 16) |
| `MemoryPages` | 2,048 (128 MiB) | WASM linear memory per instance |
| `HeapBytes` | 32 MiB | modeled reachable heap |
| `Steps` | 5,000,000 | interpreter steps across polls |
| `SourceBytes` | 64 KiB | UTF-8 source |
| `OutputBytes` | 512 KiB | final JSON value |
| `LogBytes` | 64 KiB | retained console text; see `Stats.LogsTruncated` |
| `Depth` | 32 | maximum crossing value depth (max 64 in the bridge) |
| `HostBytes` | 8 MiB | cumulative host call traffic per execution |
| `MaxCalls` / `MaxPending` | 64 / 64 | total / queued plus active host calls |
| `MaxParallel` | 8 | concurrent Go handlers across the runtime |
| `MaxConcurrent` | 4 | concurrent compilations and executions |

Every complete ABI frame is limited to 1 MiB. Snapshots are currently carried in one response frame as a JSON string, so the bridge caps serialized state at 349,525 bytes; a larger state fails suspension with `*SuspendError` and the run continues. Snapshots are build-pinned and intended only for trusted storage.

The embedded interpreter starts from a shared immutable image and copies only changed data pages per execution. Wazero's memory pool retains up to four cleared buffers of at most 8 MiB each per runtime; larger buffers are dropped. This is Go/WASM memory accounting, not a process-wide RSS limit.

# psychoscript pull ABI

One anonymous WASI instance, one owner goroutine, one program. The guest exposes the host-provided globals, including nested namespace objects; there is no implicit `host` global. It never imports a Go callback or accepts another start. No instance reuse, reentrancy, shared memory or snapshot serialization inside the instance.

## Transport

| Export | Contract |
| --- | --- |
| `memory` | WASM32 linear memory |
| `__stack_pointer` | wasm32 stack boundary at rest; the only mutable WASM global |
| `ps_abi_version() -> i32` | must match the [host compatibility check](../internal/wasm/boot.go); current version 6 |
| `ps_bootstrap() -> i64` | initialize the built-ins and return the packed initial input region |
| `ps_reserve(len: i32) -> i32` | grow the input slot if necessary and return its current address |
| `ps_exchange(len: i32) -> i64` | consume the first `len` bytes of the input slot and return the packed response region |

Addresses and lengths are unsigned. Regions are packed as `(u64(ptr) << 32) | len`; zero is failure. Frames are UTF-8 JSON, 1–1,048,576 bytes each including any whitespace. No NUL terminator. The guest owns two disjoint vectors. Go cannot supply a pointer or a capacity to Rust.

### Trusted initialization

`New` creates a private anonymous instance, checks ABI compatibility, and calls `ps_bootstrap` **before any execution**. Compiling the constant `0` initializes psychoscript's process-local built-in image without running a program. No caller source, credentials, callbacks or execution state are involved. This instance uses WASI's deterministic defaults and is then closed. The Go engine retains an immutable copy of the changed linear-memory suffix plus the input-slot address and size. It never saves memory from an execution.

This is specific to the pinned, stack-first, non-shared WASM artifact. Heap pointers and function-table indices are guest-relative. The only mutable global, `__stack_pointer`, must be back at its original value after the call. Go skips the stack and unchanged data pages. Each execution gets a new module with its own tables, globals, real clocks and randomness. Go grows its memory through wazero, respecting the page limit, and copies in the initialized bytes. No persistent image, live VM, suspended program or writable memory is shared. On an artifact change, recheck these assumptions and run `TestReactor/boot_image`.

### Compile-only images

For explicit `Runtime.Compile`, a separate private module gets the built-ins image and a single `compile` request. It has no run ID or host registrations and cannot access caller clocks or randomness. Only a successful `compiled` response allows image creation. The bridge holds upstream's immutable `Compiled`, not a VM, driver or suspended program. Upstream's serializable `CompiledModule` is for synchronous modules, not the async program bodies accepted here.

The engine checks the restored stack pointer and input region and finds the first non-stack page that differs from a pristine module. If the suffix starts at the same address as the built-ins, the engine compares it against the immutable built-ins and any zero-filled growth in 128-byte blocks. It packs adjacent changed blocks into at most 128 spans. A different layout, too many spans or no space saving selects a full suffix instead. Both paths copy the data into Go-owned memory before the private module closes. It can include compiler data, source, allocator scratch and the mailbox. It is not a portable bytecode format. Users cannot import or export these images. No memory from a run is ever captured.

Each `Program`/`Script` run grows a new module through wazero and copies either the full suffix or the shared built-ins followed by the program's changed spans. No guest call occurs until reconstruction is complete. It sends `run` rather than source. `TestReactor/compiled_image` compares every non-stack byte with an independent compilation and runs the same image twice. Recheck it along with the boot guard after changing the artifact.

### Frame ownership

The initial input slot holds 1,024 bytes. Go calls `ps_reserve` only if a request is larger than the current slot, then checks the new address. Go overwrites the full request, passing only its length to `ps_exchange`. The guest consumes the input synchronously and returns a separate output region. Go checks lengths, offsets, nonoverlap and read/write success. It copies decoded strings and raw JSON into Go-owned memory **before any other guest call**. Only offsets, never borrowed views, survive calls or memory growth.

For a batch of replies, Go validates each successful value before including it. Values of 4 KiB or more stay in the callback's transferred slice instead of being copied to an intermediate JSON buffer. The owner counts all parts, including the envelope, against the same frame limit. It reserves first, then copies the parts in order into a single write-through view of the input slot. Callbacks never see this view. The wire format is unchanged.

The caller releases the input for reuse when the exchange returns. Starting the next exchange releases the previous output; closing the module releases both slots. There are no per-frame alloc/free calls on the common path. Invalid transport, a trap or cancellation ends the instance immediately without further guest calls. Go disables default `_start` and requests only optional `_initialize` on instantiation.

## Requests

The Go request, response and reply encoders live in `internal/wasm/protocol.go` and `internal/wasm/replies.go`. Each exchange uses one externally tagged JSON value. Whitespace here is for readability. Call IDs are positive integers encoded as decimal strings, scoped to this execution. The guest issues them in increasing order; invalid arguments can leave gaps. Go rejects repeated or decreasing IDs without retaining an ever-growing history. Replies can arrive in any order. Go assigns the run ID; no guest field selects a run or conveys authority.

```json
{"start":{"source":"return await tools.double({n:21})","typescript":false,"run":"7","globals":[{"name":"tools","namespace":[{"name":"double","kind":"idempotent"}]}],"bindings":{"answer":42},"limits":{"steps":5000000,"heap":33554432,"source":65536,"output":524288,"logs":65536,"depth":32,"calls":64}}}
```

```json
{"compile":{"source":"return await tools.double({n:21})","max_source_bytes":65536,"typescript":false}}
```

```json
{"run":{"run":"8","globals":[],"limits":{"steps":5000000,"heap":33554432,"source":65536,"output":524288,"logs":65536,"depth":32,"calls":64}}}
```

```json
{"resume":{"state":"{\"format\":4,...}","globals":[],"limits":{"steps":5000000,"heap":33554432,"source":65536,"output":524288,"logs":65536,"depth":32,"calls":64}}}
```

```json
{"suspend":{"max_bytes":1048576}}
```

```json
"poll"
```

```json
{"resolve":[{"ok":{"id":"1","value":42}}]}
```

```json
{"resolve":[{"error":{"id":"2"}},{"ok":{"id":"3","value":null}}]}
```

```json
{"resolve":[{"error":{"id":"4","kind":"Denied","message":"tool failed","suggestions":["try read"]}}]}
```

Each `globals` entry is `{"name": ...}` for a callable binding or `{"name": ..., "namespace": [...]}` for an object of nested entries. An optional leaf `kind` is `"function"`/omitted, `"idempotent"`, or `"durable"`. Namespace entries use the same shape recursively. Present call names are the dot-joined path (`tools.double`); Go validates that names are ASCII identifiers, so the separator is unambiguous. The bridge rejects empty names, duplicate siblings, empty namespaces, invalid kinds, more than 1,024 functions and depth over 64.

`bindings` are optional JSON values bound in the program's outer scope. `typescript` enables erasable TypeScript syntax. `resume.state` is the serialized snapshot JSON as a string, preserving the exact bytes produced by `suspend`. Snapshots are capped at 349,525 bytes so the encoded state fits one 1 MiB frame; a larger state is refused with a `suspend_error` and the run continues. Snapshot state is build-pinned and restored by the vendored upstream interpreter; a malformed, changed, cross-build or globals-mismatched state returns a `failed` response of kind `snapshot`.

A fresh reactor accepts `start` (source), `compile` (prepare only), or `resume` (snapshot). A compiled reactor accepts only `run`, exactly once. `suspend` is legal while a run is active and requests a snapshot without blocking the caller; the run answers with either a terminal `suspended` response or a pending frame carrying `suspend_error`. `poll` is legal only after `ready`. A nonempty `resolve` batch is legal after `ready` or `waiting`, for previously issued, unresolved calls only. Go drains at most eight immediately available completions in receive order, without waiting to fill the batch. If the next reply would exceed the frame or remaining traffic budget it is held for the next turn, still counted as pending. The owner checks its budget before sending it. An unknown ID, repeated completion, bad transition, duplicate registration or malformed request fails the instance. There is no retry after a protocol failure.

## Responses

```json
{"status":"compiled"}
```

```json
{"status":"ready","calls":[]}
```

```json
{"status":"waiting","calls":[{"id":"1","name":"tools.double","key":"7:1","phase":"call","arg":{"n":21}}]}
```

```json
{"status":"waiting","calls":[],"suspend_error":{"message":"The run can't be suspended while tools.read is running.","running":[{"key":"7:2","path":"tools.read"}]}}
```

```json
{"status":"done","value":42,"logs":[],"truncated":false}
```

```json
{"status":"suspended","state":"{\"format\":4,...}"}
```

```json
{"status":"failed","error":{"kind":"compile","code":"ParseError","message":"SyntaxError: …","line":1,"column":8},"logs":[],"truncated":false}
```

Every pending call carries `id`, `name`, `key` (the stable upstream call key), `phase`, `arg`, and optional `state`. Phases are:

- `call`: regular or idempotent function callback; `state` is absent.
- `start`: durable `Start`, returning serialized JSON state; `state` is absent.
- `wait`: durable `Wait`, receiving both `arg` and persisted `state`.
- `cancel`: durable `Cancel`, receiving both `arg` and persisted `state`.

A pending frame may also include `suspend_error` when a requested suspend was refused; the run continues and Go notifies the waiting `Suspend` call. A terminal `suspended` response carries `state` as a JSON string containing the exact bytes for `resume`. `failed` kinds are `compile`, `js`, `host`, `budget`, `trap`, `protocol`, and `snapshot`. Go decodes unknown fields strictly and validates each response shape before dispatch.

## Scheduling and lifetime

`Driver` pins `Program::run_resumable_async()` across exchanges and polls exactly once per exchange, outside all queue locks. The vendored upstream patch adds a nonblocking `Suspender::request`/`take_reply` pair: Go sends `suspend`, the driver requests a snapshot, and the next poll reaches a safe point or returns `suspend_error` while keeping the run alive. On wasm32 the upstream driver yields long compute stretches after roughly 1 ms, letting Go deliver suspend requests between exchanges without a second thread.

Each `HostFunction::new_async` queues a call and installs a slot waker. Resolve fills slots, releases the lock, wakes the relevant tasks and advances the same program. A pending future without a self-wake or outstanding slot fails instead of spinning. The Go owner selects between available global slots and replies, so a full pool cannot prevent receiving a completion. On `ready` it polls if neither is immediately available; on `waiting` it blocks with cancellation. Callbacks never touch the instance. The owner cancels the run on exit; late senders can always exit via the canceled context and release their slot.

On suspension the driver returns a snapshot and drops the live instance; `resume` restores it into a fresh instance with freshly attached host globals. The upstream interpreter restores limits and consumed active time, re-issues idempotent calls with their saved keys, and resumes durable calls at `wait`. Host callbacks are Go closures and are not serialized; only their path, kind, and snapshot-relevant shape are part of the host-globals identity checked on resume.

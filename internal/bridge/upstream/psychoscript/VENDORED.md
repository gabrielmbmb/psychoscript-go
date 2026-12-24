# Vendored psychoscript

Source: [PsychoScript v0.21.0](https://github.com/anomalyco/psychoscript/tree/v0.21.0) at commit
`430022e57b26604c9ea329e3c05abd0f8b3e83ba` (Rust crate `psychoscript` 0.10.3).

Local patch:

- `Suspender::request(max_bytes)` requests suspension without waiting.
- `Suspender::take_reply()` polls the answer to a request.

These let the single-threaded WASM bridge drive `Program::run_resumable_async`
and surface `SuspendError` between polls without requiring a second thread.

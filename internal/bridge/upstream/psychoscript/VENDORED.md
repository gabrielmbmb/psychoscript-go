# Vendored psychoscript

Source: https://github.com/anomalyco/psychoscript at commit
`0dec2e3196072e559439b90e69416b3b641874e3` (crate `psychoscript` 0.9.0).

Local patch:

- `Suspender::request(max_bytes)` requests suspension without waiting.
- `Suspender::take_reply()` polls the answer to a request.

These let the single-threaded WASM bridge drive `Program::run_resumable_async`
and surface `SuspendError` between polls without requiring a second thread.

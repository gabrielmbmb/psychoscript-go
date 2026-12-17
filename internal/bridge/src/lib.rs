use psychoscript::{
    Call as PsCall, Code, CompileOptions, Compiled, Data, Diagnostic, DiagnosticKind, DurableCall,
    DurableFunction, Failure, HostFunction, HostResult, HostValue, Interrupted, Limits, Outcome,
    ProgramOptions, RunOutcome, Runtime, Snapshot, SuspendError as PsSuspendError, Suspender,
};
use serde::Deserialize;
use serde_json::{Value, json};
use std::{
    cell::RefCell,
    collections::{BTreeMap, HashSet},
    future::{Future, poll_fn},
    io::{self, Write},
    pin::Pin,
    sync::{
        Arc, Mutex,
        atomic::{AtomicBool, Ordering},
    },
    task::{Context, Poll, Wake, Waker},
};

const FRAME: usize = 1 << 20;
// Snapshots cross the ABI as a JSON string inside the terminal response. A
// JSON snapshot expands by at most 2x when embedded as a string (quotes and
// backslashes), so a third of the frame leaves room for the envelope.
const MAX_SNAPSHOT_BYTES: usize = FRAME / 3;
const MAX_FUNCTIONS: usize = 1024;
const MAX_GLOBAL_DEPTH: usize = 64;

// Reject oversized output during serialization, before escaped strings can
// expand to many times the frame budget. Only used for JSON and its envelope.
#[derive(Default)]
struct Frame(Vec<u8>);

impl Write for Frame {
    fn write(&mut self, bytes: &[u8]) -> io::Result<usize> {
        if bytes.len() > FRAME - self.0.len() {
            return Err(io::ErrorKind::FileTooLarge.into());
        }
        self.0.extend_from_slice(bytes);
        Ok(bytes.len())
    }

    fn flush(&mut self) -> io::Result<()> {
        Ok(())
    }
}

// Scan fixed blocks to amortize wazero's per-loop cancellation check.
fn needs_escape(s: &[u8]) -> bool {
    let special = |b: u8| b < 0x20 || b == b'"' || b == b'\\';
    let (blocks, tail) = s.as_chunks::<16>();
    blocks
        .iter()
        .any(|block| block.iter().fold(false, |found, &b| found | special(b)))
        || tail.iter().copied().any(special)
}

impl Frame {
    // Send unescaped runs straight to the bounded writer. A single newline
    // shouldn't send the whole string through a byte-at-a-time encoder.
    // Only ASCII bytes need escaping; a chunk can split a UTF-8 sequence
    // because non-ASCII bytes always pass through unchanged, in order.
    fn string(&mut self, s: &str) -> io::Result<()> {
        const CHUNK: usize = 256;
        const HEX: &[u8] = b"0123456789abcdef";
        let bytes = s.as_bytes();
        self.write_all(b"\"")?;
        let mut start = 0;
        for (i, chunk) in bytes.chunks(CHUNK).enumerate() {
            if !needs_escape(chunk) {
                continue;
            }
            let offset = i * CHUNK;
            self.write_all(&bytes[start..offset])?;
            let mut escaped = [0u8; CHUNK * 6];
            let mut n = 0;
            for &b in chunk {
                let code = match b {
                    b'"' | b'\\' => b,
                    b'\n' => b'n',
                    b'\r' => b'r',
                    b'\t' => b't',
                    8 => b'b',
                    12 => b'f',
                    0..=31 => {
                        // Other controls use the six-byte \\u00xx form.
                        escaped[n..n + 6].copy_from_slice(&[
                            b'\\',
                            b'u',
                            b'0',
                            b'0',
                            HEX[(b >> 4) as usize],
                            HEX[(b & 15) as usize],
                        ]);
                        n += 6;
                        continue;
                    }
                    _ => {
                        escaped[n] = b;
                        n += 1;
                        continue;
                    }
                };
                escaped[n] = b'\\';
                escaped[n + 1] = code;
                n += 2;
            }
            self.write_all(&escaped[..n])?;
            start = offset + chunk.len();
        }
        self.write_all(&bytes[start..])?;
        self.write_all(b"\"")
    }

    fn value(&mut self, value: &Value) -> io::Result<()> {
        match value {
            Value::String(s) if s.len() >= 64 => self.string(s)?,
            Value::Array(items) => {
                self.write_all(b"[")?;
                for (i, item) in items.iter().enumerate() {
                    if i != 0 {
                        self.write_all(b",")?;
                    }
                    self.value(item)?;
                }
                self.write_all(b"]")?;
            }
            Value::Object(fields) => {
                self.write_all(b"{")?;
                for (i, (key, item)) in fields.iter().enumerate() {
                    if i != 0 {
                        self.write_all(b",")?;
                    }
                    serde_json::to_writer(&mut *self, key)?;
                    self.write_all(b":")?;
                    self.value(item)?;
                }
                self.write_all(b"}")?;
            }
            _ => serde_json::to_writer(self, value)?,
        }
        Ok(())
    }
}

// The upstream default opens /dev/urandom, which is intentionally unavailable.
struct SystemRandom;
impl psychoscript::RandomProvider for SystemRandom {
    fn fill_bytes(&self, out: &mut [u8]) -> Result<(), String> {
        getrandom::fill(out).map_err(|_| "randomness unavailable".into())
    }
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct Global {
    name: String,
    #[serde(default)]
    kind: Option<String>,
    #[serde(default)]
    namespace: Option<Vec<Global>>,
}

#[derive(Deserialize)]
#[serde(rename_all = "lowercase", deny_unknown_fields)]
enum Request {
    Compile {
        source: String,
        max_source_bytes: usize,
        #[serde(default)]
        typescript: bool,
    },
    Run {
        run: String,
        #[serde(default)]
        globals: Vec<Global>,
        #[serde(default)]
        bindings: BTreeMap<String, Value>,
        limits: Budget,
    },
    Start {
        source: String,
        run: String,
        #[serde(default)]
        globals: Vec<Global>,
        #[serde(default)]
        bindings: BTreeMap<String, Value>,
        #[serde(default)]
        typescript: bool,
        limits: Budget,
    },
    Resume {
        state: String,
        #[serde(default)]
        globals: Vec<Global>,
        limits: Budget,
    },
    Suspend {
        #[serde(default)]
        max_bytes: Option<usize>,
    },
    Poll,
    Resolve(Vec<Reply>),
}

#[derive(Clone, Deserialize)]
#[serde(deny_unknown_fields)]
struct Budget {
    steps: u64,
    heap: u64,
    output: usize,
    logs: usize,
    depth: usize,
    source: usize,
    calls: usize,
}

#[derive(Deserialize)]
#[serde(rename_all = "lowercase", deny_unknown_fields)]
enum Reply {
    Ok {
        id: String,
        value: Value,
    },
    Error {
        id: String,
        #[serde(default)]
        kind: Option<String>,
        #[serde(default)]
        message: Option<String>,
        #[serde(default)]
        suggestions: Vec<String>,
    },
}

#[derive(Default)]
struct Slot {
    waker: Option<Waker>,
    result: Option<HostResult>,
}

struct Call<'a> {
    id: &'a str,
    name: &'a str,
    key: &'a str,
    phase: &'a str,
    arg: &'a Value,
    state: Option<&'a Value>,
}

#[derive(Default)]
struct Queue {
    slots: BTreeMap<String, Slot>,
    calls: Frame,
    count: usize,
    overflow: bool,
}

// Serialize calls once, as they arrive. This enforces the byte budget without
// retaining a second JSON tree or re-encoding all arguments on every yield.
impl Queue {
    const PREFIX: &[u8] = br#"{"calls":["#;

    fn push(&mut self, call: Call<'_>) -> io::Result<()> {
        let prefix = if self.calls.0.is_empty() {
            Self::PREFIX
        } else {
            b","
        };
        self.calls.write_all(prefix)?;
        self.calls.write_all(br#"{"id":"#)?;
        serde_json::to_writer(&mut self.calls, call.id)?;
        self.calls.write_all(br#","name":"#)?;
        serde_json::to_writer(&mut self.calls, call.name)?;
        self.calls.write_all(br#","key":"#)?;
        serde_json::to_writer(&mut self.calls, call.key)?;
        self.calls.write_all(br#","phase":"#)?;
        serde_json::to_writer(&mut self.calls, call.phase)?;
        self.calls.write_all(br#","arg":"#)?;
        self.calls.value(call.arg)?;
        if let Some(state) = call.state {
            self.calls.write_all(br#","state":"#)?;
            self.calls.value(state)?;
        }
        self.calls.write_all(b"}")
    }

    fn pending(&mut self, ready: bool, suspend_error: Option<&Value>) -> io::Result<Vec<u8>> {
        let mut frame = std::mem::take(&mut self.calls);
        if frame.0.is_empty() {
            frame.write_all(Self::PREFIX)?;
        }
        frame.write_all(br#"],"status":""#)?;
        frame.write_all(if ready { b"ready" } else { b"waiting" })?;
        frame.write_all(b"\"")?;
        if let Some(error) = suspend_error {
            let encoded =
                serde_json::to_vec(error).map_err(|_| io::Error::other("suspend error"))?;
            frame.write_all(br#","suspend_error":"#)?;
            frame.write_all(&encoded)?;
        }
        frame.write_all(b"}")?;
        Ok(frame.0)
    }
}
type Shared = Arc<Mutex<Queue>>;

fn reject(message: &'static str) -> HostValue {
    Failure::new("HostError", message).into()
}

fn reject_reply(kind: Option<&str>, message: Option<&str>, suggestions: &[String]) -> HostValue {
    let kind = kind.filter(|s| !s.is_empty()).unwrap_or("HostError");
    let message = message
        .filter(|s| !s.is_empty())
        .unwrap_or("host function failed");
    let mut failure = Failure::new(kind, message.to_owned());
    if !suggestions.is_empty() {
        failure = failure.suggestions(suggestions.iter().cloned());
    }
    failure.into()
}

struct HostRequest {
    name: String,
    key: String,
    phase: &'static str,
    arg: Value,
    state: Option<Value>,
}

fn normalize_args(args: &[HostValue]) -> Result<Value, HostValue> {
    match args {
        [] => Ok(Value::Null),
        [arg] => arg.to_json().ok_or_else(|| reject("invalid argument")),
        _ => Err(reject("expected at most one JSON argument")),
    }
}

async fn invoke(shared: Shared, request: HostRequest, max: usize) -> HostResult {
    let id = {
        let mut q = shared.lock().unwrap();
        q.count += 1;
        if q.overflow || q.count > max {
            q.overflow = true;
            return Err(reject("call limit"));
        }
        let id = q.count.to_string();
        let call = Call {
            id: &id,
            name: &request.name,
            key: &request.key,
            phase: request.phase,
            arg: &request.arg,
            state: request.state.as_ref(),
        };
        if q.push(call).is_err() {
            q.overflow = true;
            return Err(reject("frame limit"));
        }
        q.slots.insert(id.clone(), Slot::default());
        id
    };
    poll_fn(|cx| {
        let mut q = shared.lock().unwrap();
        let slot = q.slots.get_mut(&id).unwrap();
        if let Some(result) = slot.result.take() {
            q.slots.remove(&id);
            Poll::Ready(result)
        } else {
            slot.waker = Some(cx.waker().clone());
            Poll::Pending
        }
    })
    .await
}

async fn invoke_call(
    shared: Shared,
    name: String,
    call: PsCall,
    args: Vec<HostValue>,
    max: usize,
) -> HostResult {
    let arg = normalize_args(&args)?;
    invoke(
        shared,
        HostRequest {
            name,
            key: call.key(),
            phase: "call",
            arg,
            state: None,
        },
        max,
    )
    .await
}

#[derive(Default)]
struct Signal(AtomicBool);
impl Wake for Signal {
    fn wake(self: Arc<Self>) {
        self.0.store(true, Ordering::Relaxed);
    }
}

enum Response {
    Compiled,
    Pending(Vec<u8>),
    Terminal(Value),
}

struct Driver {
    future: Pin<Box<dyn Future<Output = Result<RunOutcome, Interrupted>>>>,
    suspender: Suspender,
    queue: Shared,
    signal: Arc<Signal>,
    ready: bool,
    suspend_error: Option<Value>,
    immediate: Option<RunOutcome>,
}

fn valid_budget(b: &Budget) -> bool {
    b.steps != 0
        && b.heap != 0
        && b.output != 0
        && b.source != 0
        && b.calls != 0
        && (1..=64).contains(&b.depth)
}

fn valid_globals(entries: &[Global], depth: usize, count: &mut usize) -> bool {
    if depth > MAX_GLOBAL_DEPTH {
        return false;
    }
    let mut names = HashSet::new();
    for entry in entries {
        if entry.name.is_empty() || !names.insert(entry.name.as_str()) {
            return false;
        }
        match &entry.namespace {
            Some(children) => {
                if entry.kind.is_some()
                    || children.is_empty()
                    || !valid_globals(children, depth + 1, count)
                {
                    return false;
                }
            }
            None => {
                if let Some(kind) = entry.kind.as_deref()
                    && !matches!(kind, "function" | "idempotent" | "durable")
                {
                    return false;
                }
                *count += 1;
                if *count > MAX_FUNCTIONS {
                    return false;
                }
            }
        }
    }
    true
}

fn join_path(prefix: &str, name: &str) -> String {
    if prefix.is_empty() {
        name.to_owned()
    } else {
        format!("{prefix}.{name}")
    }
}

fn host_value(kind: Option<&str>, path: String, queue: &Shared, calls: usize) -> HostValue {
    match kind.unwrap_or("function") {
        "function" | "idempotent" => {
            let idempotent = kind == Some("idempotent");
            let q = queue.clone();
            let mut function = HostFunction::new_async(move |args, call: PsCall| {
                let q = q.clone();
                let name = path.clone();
                async move { invoke_call(q, name, call, args, calls).await }
            });
            if idempotent {
                function = function.idempotent();
            }
            function.into()
        }
        "durable" => {
            let start_queue = queue.clone();
            let start_path = path.clone();
            let start = move |args: Vec<HostValue>, call: PsCall| {
                let q = start_queue.clone();
                let name = start_path.clone();
                async move {
                    let key = call.key();
                    let arg = normalize_args(&args)?;
                    let value = invoke(
                        q,
                        HostRequest {
                            name,
                            key,
                            phase: "start",
                            arg,
                            state: None,
                        },
                        calls,
                    )
                    .await?;
                    let json = value
                        .to_json()
                        .ok_or_else(|| reject("invalid durable state"))?;
                    Ok(Data::from_json(&json))
                }
            };
            let wait_queue = queue.clone();
            let wait_path = path.clone();
            let wait = move |data: Data, call: DurableCall| {
                let q = wait_queue.clone();
                let name = wait_path.clone();
                async move {
                    let key = call.call.key();
                    let arg = normalize_args(&call.args)?;
                    let state = data.to_json();
                    invoke(
                        q,
                        HostRequest {
                            name,
                            key,
                            phase: "wait",
                            arg,
                            state: Some(state),
                        },
                        calls,
                    )
                    .await
                }
            };
            let cancel_queue = queue.clone();
            let cancel_path = path;
            let cancel = move |data: Data, call: DurableCall| {
                let q = cancel_queue.clone();
                let name = cancel_path.clone();
                async move {
                    let key = call.call.key();
                    if let Ok(arg) = normalize_args(&call.args) {
                        let state = data.to_json();
                        let _ = invoke(
                            q,
                            HostRequest {
                                name,
                                key,
                                phase: "cancel",
                                arg,
                                state: Some(state),
                            },
                            calls,
                        )
                        .await;
                    }
                }
            };
            DurableFunction::new(start, wait, cancel).into()
        }
        _ => Failure::new("HostError", "invalid binding kind").into(),
    }
}

fn host_globals(
    entries: &[Global],
    prefix: &str,
    queue: &Shared,
    calls: usize,
) -> Vec<(String, HostValue)> {
    entries
        .iter()
        .map(|entry| {
            let path = join_path(prefix, &entry.name);
            let value = match &entry.namespace {
                Some(children) => HostValue::object(host_globals(children, &path, queue, calls)),
                None => host_value(entry.kind.as_deref(), path, queue, calls),
            };
            (entry.name.clone(), value)
        })
        .collect()
}

fn limits_for(b: &Budget) -> Limits {
    Limits {
        max_steps: Some(b.steps),
        max_heap_bytes: Some(b.heap),
        max_source_bytes: Some(b.source),
        max_result_bytes: Some(b.output),
        max_output_bytes: Some(b.logs),
        max_value_depth: Some(b.depth),
        ..Default::default()
    }
}

fn runtime_for(globals: Vec<(String, HostValue)>, b: &Budget) -> Runtime {
    Runtime::make()
        .random(SystemRandom)
        .globals(move |_| globals.clone())
        .limits(limits_for(b))
}

fn suspend_error_json(error: PsSuspendError) -> Value {
    json!({
        "message": error.message,
        "running": error.running.into_iter().map(|call| json!({
            "key": call.key,
            "path": call.path,
        })).collect::<Vec<_>>(),
    })
}

fn suspended_value(state: &Snapshot) -> Value {
    match String::from_utf8(psychoscript::to_bytes(state)) {
        Ok(state) => json!({"status":"suspended","state":state}),
        Err(_) => {
            json!({"status":"failed","error":{"kind":"protocol","message":"invalid snapshot encoding"}})
        }
    }
}

fn terminal_outcome(outcome: RunOutcome) -> Response {
    match outcome {
        RunOutcome::Done(outcome) => Response::Terminal(finish(outcome)),
        RunOutcome::Suspended(suspended) => Response::Terminal(suspended_value(&suspended.state)),
    }
}

enum ResumeFailure {
    Protocol,
    Snapshot(String),
}

impl Driver {
    fn from_program(program: psychoscript::Program, queue: Shared) -> Self {
        let suspender = program.suspender();
        Self {
            future: Box::pin(program.run_resumable_async()),
            suspender,
            queue,
            signal: Arc::default(),
            ready: true,
            suspend_error: None,
            immediate: None,
        }
    }

    fn start(
        code: Code<'_>,
        run: String,
        globals: Vec<Global>,
        bindings: BTreeMap<String, Value>,
        typescript: bool,
        b: Budget,
    ) -> Option<Self> {
        if !valid_budget(&b) {
            return None;
        }
        let mut count = 0;
        if !valid_globals(&globals, 0, &mut count) {
            return None;
        }
        let queue = Shared::default();
        let globals = host_globals(&globals, "", &queue, b.calls);
        let runtime = runtime_for(globals, &b);
        let mut options = ProgramOptions::new().run_id(run);
        if typescript {
            options = options.typescript(true);
        }
        if !bindings.is_empty() {
            options = options.bindings(
                bindings
                    .into_iter()
                    .map(|(name, value)| (name, Data::from_json(&value))),
            );
        }
        let program = runtime.program(code, &options);
        Some(Self::from_program(program, queue))
    }

    fn resume(state: &str, globals: Vec<Global>, b: Budget) -> Result<Self, ResumeFailure> {
        if !valid_budget(&b) {
            return Err(ResumeFailure::Protocol);
        }
        let mut count = 0;
        if !valid_globals(&globals, 0, &mut count) {
            return Err(ResumeFailure::Protocol);
        }
        let queue = Shared::default();
        let globals = host_globals(&globals, "", &queue, b.calls);
        let runtime = runtime_for(globals, &b);
        let program = runtime
            .resume_bytes(state.as_bytes())
            .map_err(|error| ResumeFailure::Snapshot(error.message))?;
        Ok(Self::from_program(program, queue))
    }

    fn request_suspend(&mut self, max_bytes: Option<usize>) {
        let max_bytes =
            Some(max_bytes.map_or(MAX_SNAPSHOT_BYTES, |limit| limit.min(MAX_SNAPSHOT_BYTES)));
        match self.suspender.request(max_bytes) {
            Ok(None) => {}
            Ok(Some(outcome)) => self.immediate = Some(outcome),
            Err(error) => self.suspend_error = Some(suspend_error_json(error)),
        }
    }

    fn resolve(&mut self, replies: Vec<Reply>) -> Option<()> {
        if replies.is_empty() {
            return None;
        }
        let mut wakes = Vec::new();
        {
            let mut queue = self.queue.lock().unwrap();
            for reply in replies {
                let (id, result) = match reply {
                    Reply::Ok { id, value } => (id, Ok(HostValue::from_json(&value))),
                    Reply::Error {
                        id,
                        kind,
                        message,
                        suggestions,
                    } => (
                        id,
                        Err(reject_reply(
                            kind.as_deref(),
                            message.as_deref(),
                            &suggestions,
                        )),
                    ),
                };
                let slot = queue.slots.get_mut(&id)?;
                wakes.push(slot.waker.take()?);
                slot.result = Some(result);
            }
        }
        for w in wakes {
            w.wake();
        }
        Some(())
    }

    fn step(&mut self) -> Response {
        if let Some(outcome) = self.immediate.take() {
            return terminal_outcome(outcome);
        }
        self.signal.0.store(false, Ordering::Relaxed);
        let waker = Waker::from(self.signal.clone());
        let poll = self.future.as_mut().poll(&mut Context::from_waker(&waker));
        if let Some(reply) = self.suspender.take_reply() {
            match reply {
                Err(error) => self.suspend_error = Some(suspend_error_json(error)),
                Ok(outcome) => {
                    if !matches!(poll, Poll::Ready(_)) {
                        self.immediate = Some(outcome);
                    }
                }
            }
        }
        let mut queue = self.queue.lock().unwrap();
        if queue.overflow {
            return failure("budget", "call or frame limit");
        }
        match poll {
            Poll::Ready(Ok(RunOutcome::Done(outcome))) => Response::Terminal(finish(outcome)),
            Poll::Ready(Ok(RunOutcome::Suspended(suspended))) => {
                Response::Terminal(suspended_value(&suspended.state))
            }
            Poll::Ready(Err(_)) => failure("trap", "program interrupted"),
            Poll::Pending => {
                self.ready = self.signal.0.load(Ordering::Relaxed);
                if !self.ready && queue.slots.is_empty() {
                    return failure("js", "pending without a wake source");
                }
                let suspend_error = self.suspend_error.take();
                match queue.pending(self.ready, suspend_error.as_ref()) {
                    Ok(bytes) => Response::Pending(bytes),
                    Err(_) => failure("budget", "response frame limit"),
                }
            }
        }
    }
}

fn failure(kind: &str, message: &str) -> Response {
    Response::Terminal(json!({"status":"failed","error":{"kind":kind,"message":message}}))
}

fn finish(outcome: Outcome) -> Value {
    let mut response = match outcome.json() {
        Ok(value) => {
            let mut response = json!({"status":"done"});
            response["value"] = value;
            response
        }
        Err(d) => diagnostic(&d),
    };
    response["logs"] = outcome.log_lines().into();
    response["truncated"] = outcome.truncated.into();
    response
}

fn diagnostic(d: &Diagnostic) -> Value {
    let kind = match d.kind {
        DiagnosticKind::ParseError | DiagnosticKind::UnsupportedSyntax => "compile",
        DiagnosticKind::ExecutionFailure | DiagnosticKind::InvalidDataValue => "js",
        DiagnosticKind::Host(_) => "host",
        _ => "budget",
    };
    let (line, column) = d.location.unwrap_or_default();
    json!({"status":"failed","error":{
        "kind":kind,"message":d.message_lossy(),"line":line,"column":column,"code":d.kind.name()
    }})
}

#[derive(Default)]
enum Reactor {
    #[default]
    Fresh,
    // Compilation has not constructed a VM or installed any host bindings.
    Compiled(Compiled),
    Running(Driver),
    Finished,
}

impl Reactor {
    fn advance(&mut self, req: Request) -> Option<Response> {
        match req {
            Request::Compile {
                source,
                max_source_bytes,
                typescript,
            } if matches!(self, Self::Fresh) && max_source_bytes > 0 => {
                let runtime = Runtime::make().limits(Limits {
                    max_source_bytes: Some(max_source_bytes),
                    ..Default::default()
                });
                let options = CompileOptions::new().typescript(typescript);
                match runtime.compile_with(&source, &options) {
                    Ok(compiled) => {
                        *self = Self::Compiled(compiled);
                        return Some(Response::Compiled);
                    }
                    Err(d) => return Some(Response::Terminal(diagnostic(&d))),
                }
            }
            Request::Run {
                run,
                globals,
                bindings,
                limits,
            } => {
                let Self::Compiled(compiled) = self else {
                    return None;
                };
                if compiled.code().len() > limits.source {
                    return Some(failure("budget", "source limit"));
                }
                *self = Self::Running(Driver::start(
                    Code::Compiled(compiled),
                    run,
                    globals,
                    bindings,
                    false,
                    limits,
                )?);
            }
            Request::Start {
                source,
                run,
                globals,
                bindings,
                typescript,
                limits,
            } if matches!(self, Self::Fresh) => {
                *self = Self::Running(Driver::start(
                    Code::Source(&source),
                    run,
                    globals,
                    bindings,
                    typescript,
                    limits,
                )?);
            }
            Request::Resume {
                state,
                globals,
                limits,
            } if matches!(self, Self::Fresh) => match Driver::resume(&state, globals, limits) {
                Ok(driver) => *self = Self::Running(driver),
                Err(ResumeFailure::Protocol) => return None,
                Err(ResumeFailure::Snapshot(message)) => {
                    return Some(Response::Terminal(json!({
                        "status":"failed",
                        "error":{"kind":"snapshot","message":message}
                    })));
                }
            },
            Request::Suspend { max_bytes } => {
                let Self::Running(driver) = self else {
                    return None;
                };
                driver.request_suspend(max_bytes);
            }
            Request::Poll if matches!(self, Self::Running(driver) if driver.ready) => (),
            Request::Resolve(replies) => {
                let Self::Running(driver) = self else {
                    return None;
                };
                driver.resolve(replies)?;
            }
            _ => return None,
        }
        let Self::Running(driver) = self else {
            return None;
        };
        Some(driver.step())
    }

    fn exchange(&mut self, input: &[u8]) -> Vec<u8> {
        let response = serde_json::from_slice(input)
            .ok()
            .and_then(|req| self.advance(req))
            .unwrap_or_else(|| failure("protocol", "invalid request or transition"));
        match response {
            Response::Compiled => br#"{"status":"compiled"}"#.to_vec(),
            Response::Pending(frame) => frame,
            Response::Terminal(value) => {
                *self = Self::Finished;
                let mut frame = Frame::default();
                if frame.value(&value).is_err() {
                    return br#"{"status":"failed","error":{"kind":"budget","message":"response frame limit"}}"#.to_vec();
                }
                frame.0
            }
        }
    }
}

// Two disjoint, guest-owned slots. The owner releases the previous
// response by requesting another exchange or destroying the instance.
// No guest pointers or guessed allocation capacities come back from Go.
#[derive(Default)]
struct Mailbox {
    input: Vec<u8>,
    output: Vec<u8>,
}

thread_local! {
    static MAILBOX: RefCell<Mailbox> = RefCell::default();
    static VM: RefCell<Reactor> = RefCell::default();
}

#[unsafe(no_mangle)]
pub extern "C" fn ps_abi_version() -> u32 {
    6
}

// Compile a constant to initialize upstream's process-local built-in image
// (Strings::fresh). No program is run and no host functions are registered.
#[unsafe(no_mangle)]
pub extern "C" fn ps_bootstrap() -> u64 {
    if Runtime::make().compile("0").is_err() {
        return 0;
    }
    const INITIAL: u32 = 1024;
    (u64::from(ps_reserve(INITIAL)) << 32) | u64::from(INITIAL)
}

#[unsafe(no_mangle)]
pub extern "C" fn ps_reserve(len: u32) -> u32 {
    let len = len as usize;
    if !(1..=FRAME).contains(&len) {
        return 0;
    }
    MAILBOX.with_borrow_mut(|m| {
        if m.input.len() < len {
            m.input.resize(len, 0);
        }
        m.input.as_mut_ptr() as u32
    })
}

#[unsafe(no_mangle)]
pub extern "C" fn ps_exchange(len: u32) -> u64 {
    MAILBOX.with_borrow_mut(|m| {
        let len = len as usize;
        if len == 0 || len > m.input.len() {
            return 0;
        }
        m.output = Vec::new();
        m.output = VM.with_borrow_mut(|vm| vm.exchange(&m.input[..len]));
        let addr = m.output.as_ptr() as u32;
        (u64::from(addr) << 32) | m.output.len() as u64
    })
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn pending_frames_contain_only_new_calls() {
        let mut queue = Queue::default();
        let arg = json!({"msg": "a\"b\nλ"});
        for id in ["1", "2"] {
            queue
                .push(Call {
                    id,
                    name: "echo",
                    key: "run:1",
                    phase: "call",
                    arg: &arg,
                    state: None,
                })
                .unwrap();
        }
        let frame: Value = serde_json::from_slice(&queue.pending(false, None).unwrap()).unwrap();
        assert_eq!(
            frame,
            json!({"status":"waiting","calls":[
                {"id":"1","name":"echo","key":"run:1","phase":"call","arg":{"msg":"a\"b\nλ"}},
                {"id":"2","name":"echo","key":"run:1","phase":"call","arg":{"msg":"a\"b\nλ"}}
            ]})
        );
        let frame: Value = serde_json::from_slice(&queue.pending(true, None).unwrap()).unwrap();
        assert_eq!(frame, json!({"status":"ready","calls":[]}));
    }

    #[test]
    fn pending_frame_includes_suspend_error() {
        let mut queue = Queue::default();
        let error = json!({
            "message": "The run can't be suspended while f is running.",
            "running": [{"key": "run:1", "path": "f"}],
        });
        let frame = queue.pending(false, Some(&error)).unwrap();
        let frame: Value = serde_json::from_slice(&frame).unwrap();
        assert_eq!(
            frame,
            json!({
                "status": "waiting",
                "calls": [],
                "suspend_error": {
                    "message": "The run can't be suspended while f is running.",
                    "running": [{"key": "run:1", "path": "f"}],
                },
            })
        );
    }

    #[test]
    fn large_strings_match_serde() {
        for byte in 0..=127 {
            for offset in 0..32 {
                let mut s = "x".repeat(64 + offset);
                s.push(char::from(byte));
                s.push_str("λ🦀");
                let value = json!([{"\"":s}, true, null, 0.125]);
                let mut frame = Frame::default();
                frame.value(&value).unwrap();
                assert_eq!(frame.0, serde_json::to_vec(&value).unwrap());
            }
        }
    }

    #[test]
    fn escaped_chunks_match_serde() {
        for offset in 0..256 {
            let controls: String = (0..=31).map(char::from).collect();
            let text = format!(
                "{}🦀{}{}",
                "a".repeat(offset),
                "\\\"\nλ".repeat(150),
                controls.repeat(12)
            );
            let mut frame = Frame::default();
            frame.string(&text).unwrap();
            assert_eq!(frame.0, serde_json::to_vec(&text).unwrap());
        }
    }

    #[test]
    fn frame_limit_includes_escaping_and_envelope() {
        let mut frame = Frame::default();
        frame.string(&"\n".repeat(FRAME / 2 - 1)).unwrap();
        assert_eq!(frame.0.len(), FRAME);
        frame.0.clear();
        assert!(frame.string(&"\n".repeat(FRAME / 2)).is_err());
        assert!(frame.0.len() <= FRAME);
        let mut queue = Queue::default();
        queue.calls.write_all(&vec![b'x'; FRAME]).unwrap();
        assert!(queue.pending(false, None).is_err());
    }

    #[test]
    fn mailbox_bounds() {
        assert_eq!(ps_reserve(0), 0);
        assert_eq!(ps_reserve(FRAME as u32 + 1), 0);
        assert_eq!(ps_exchange(0), 0);
        let p = ps_reserve(42);
        assert_ne!(p, 0);
        assert_eq!(ps_reserve(1), p);
        assert_eq!(ps_exchange(43), 0);
        assert_ne!(ps_exchange(42), 0);
    }

    #[test]
    fn rejects_bad_transitions() {
        for input in ["\"poll\"", "{\"resolve\":[]}", "garbage"] {
            let mut reactor = Reactor::default();
            let frame = reactor.exchange(input.as_bytes());
            let response: Value = serde_json::from_slice(&frame).unwrap();
            assert_eq!(response["error"]["kind"], "protocol");
        }
    }

    #[test]
    fn compile_only_then_run_once() {
        let compile = br#"{"compile":{"source":"return 42","max_source_bytes":100}}"#;
        let run = br#"{"run":{"run":"1","globals":[],"limits":{"steps":10000,"heap":33554432,"output":100,"logs":100,"depth":32,"source":100,"calls":2}}}"#;
        for invalid in [compile.as_slice(), br#""poll""#, br#"{"resolve":[]}"#] {
            let mut reactor = Reactor::default();
            assert_eq!(reactor.exchange(compile), br#"{"status":"compiled"}"#);
            let failure: Value = serde_json::from_slice(&reactor.exchange(invalid)).unwrap();
            assert_eq!(failure["error"]["kind"], "protocol");
            assert!(matches!(reactor, Reactor::Finished));
        }
        let mut reactor = Reactor::default();
        let failure: Value = serde_json::from_slice(&reactor.exchange(run)).unwrap();
        assert_eq!(failure["error"]["kind"], "protocol");
        let mut reactor = Reactor::default();
        reactor.exchange(compile);
        let done: Value = serde_json::from_slice(&reactor.exchange(run)).unwrap();
        assert_eq!(done["value"], 42);
        let failure: Value = serde_json::from_slice(&reactor.exchange(run)).unwrap();
        assert_eq!(failure["error"]["kind"], "protocol");
    }

    #[test]
    fn namespaced_globals_zero_args_and_error_messages() {
        let budget = Budget {
            steps: 10000,
            heap: 32 << 20,
            output: 100,
            logs: 100,
            depth: 32,
            source: 200,
            calls: 2,
        };
        let globals = vec![Global {
            name: "tools".into(),
            kind: None,
            namespace: Some(vec![Global {
                name: "echo".into(),
                kind: None,
                namespace: None,
            }]),
        }];
        let mut driver = Driver::start(
            r#"try { await tools.echo() } catch (e) { return e.message }"#.into(),
            "a".into(),
            globals,
            BTreeMap::new(),
            false,
            budget,
        )
        .unwrap();
        let Response::Pending(bytes) = driver.step() else {
            panic!("expected pending")
        };
        let frame: Value = serde_json::from_slice(&bytes).unwrap();
        assert_eq!(frame["status"], "waiting");
        assert_eq!(frame["calls"][0]["name"], "tools.echo");
        assert_eq!(frame["calls"][0]["arg"], Value::Null);
        let id = frame["calls"][0]["id"].as_str().unwrap().to_owned();
        assert!(
            driver
                .resolve(vec![Reply::Error {
                    id,
                    kind: None,
                    message: Some("denied".into()),
                    suggestions: Vec::new(),
                }])
                .is_some()
        );
        let Response::Terminal(value) = driver.step() else {
            panic!("expected terminal")
        };
        assert_eq!(value["status"], "done");
        assert_eq!(value["value"], "denied");
    }

    #[test]
    fn rejects_invalid_globals() {
        let budget = Budget {
            steps: 10000,
            heap: 32 << 20,
            output: 100,
            logs: 100,
            depth: 32,
            source: 100,
            calls: 2,
        };
        for globals in [
            vec![
                Global {
                    name: "f".into(),
                    kind: None,
                    namespace: None,
                },
                Global {
                    name: "f".into(),
                    kind: None,
                    namespace: None,
                },
            ],
            vec![Global {
                name: "tools".into(),
                kind: None,
                namespace: Some(Vec::new()),
            }],
            vec![Global {
                name: String::new(),
                kind: None,
                namespace: None,
            }],
        ] {
            assert!(
                Driver::start(
                    "return 1".into(),
                    "a".into(),
                    globals,
                    BTreeMap::new(),
                    false,
                    budget.clone(),
                )
                .is_none()
            );
        }
    }

    #[test]
    fn rejects_unknown_and_duplicate_replies() {
        for ids in [["1", "1"], ["2", "1"]] {
            let mut driver = Driver::start(
                "return await f(null)".into(),
                "a".into(),
                vec![Global {
                    name: "f".into(),
                    kind: None,
                    namespace: None,
                }],
                BTreeMap::new(),
                false,
                Budget {
                    steps: 10000,
                    heap: 32 << 20,
                    output: 100,
                    logs: 100,
                    depth: 32,
                    source: 100,
                    calls: 2,
                },
            )
            .unwrap();
            let Response::Pending(bytes) = driver.step() else {
                panic!("expected pending")
            };
            let frame: Value = serde_json::from_slice(&bytes).unwrap();
            assert_eq!(frame["status"], "waiting");
            assert!(
                driver
                    .resolve(
                        ids.into_iter()
                            .map(|id| Reply::Error {
                                id: id.into(),
                                kind: None,
                                message: None,
                                suggestions: Vec::new(),
                            })
                            .collect()
                    )
                    .is_none()
            );
        }
    }
}

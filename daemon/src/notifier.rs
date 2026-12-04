use crate::{
    clock::{short, Clock, LocalFuture},
    log::Log,
    state::{report, Stats},
    wakelock::Locks,
};
use serde::Deserialize;
use serde_json::Value;
use std::{
    collections::HashMap,
    ffi::{OsStr, OsString},
    fs, io,
    os::unix::ffi::OsStrExt,
    path::Path,
    process::Stdio,
    rc::Rc,
    time::Duration,
};
use tokio::{
    io::{AsyncBufReadExt, AsyncRead, AsyncWriteExt, BufReader},
    process::{Child, ChildStdin, ChildStdout, Command},
    sync::{mpsc, oneshot},
};
pub trait Post {
    fn post(&self, request: Value) -> LocalFuture<'_, Result<(), String>>;
}
#[cfg(test)]
mod tests;
#[derive(Deserialize)]
struct Reply {
    seq: u64,
    ok: bool,
    err: Option<String>,
}
// Keep draining oversized and non-UTF8 diagnostics. Partial lines survive select cancellation.
struct Lines<R> {
    reader: BufReader<R>,
    bytes: Vec<u8>,
    truncated: bool,
}
impl<R: AsyncRead + Unpin> Lines<R> {
    fn new(r: R) -> Self {
        Self {
            reader: BufReader::new(r),
            bytes: vec![],
            truncated: false,
        }
    }
    async fn next(&mut self) -> io::Result<Option<String>> {
        loop {
            let chunk = self.reader.fill_buf().await?;
            let end = chunk.iter().position(|b| *b == b'\n');
            let n = end.unwrap_or(chunk.len());
            let take = n.min(8192 - self.bytes.len());
            self.bytes.extend_from_slice(&chunk[..take]);
            self.truncated |= take < n;
            let eof = chunk.is_empty();
            self.reader.consume(n + usize::from(end.is_some()));
            if end.is_some() || eof {
                if eof && self.bytes.is_empty() {
                    return Ok(None);
                }
                let mut line = String::from_utf8_lossy(&self.bytes).into_owned();
                if self.truncated {
                    line.push_str(" [truncated]");
                }
                self.bytes.clear();
                self.truncated = false;
                return Ok(Some(line));
            }
        }
    }
}
struct Process {
    child: Child,
    input: ChildStdin,
    output: Lines<ChildStdout>,
}
fn spawn(module: &Path, log: &Log) -> io::Result<Process> {
    let mut cmd = Command::new("/system/bin/app_process");
    cmd.args(["/system/bin", "xpush.Notifier"])
        .env("CLASSPATH", module.join("notifier.dex"));
    let mut init = None;
    for name in [
        "BOOTCLASSPATH",
        "DEX2OATBOOTCLASSPATH",
        "SYSTEMSERVERCLASSPATH",
    ] {
        if std::env::var_os(name).is_some_and(|v| !v.is_empty()) {
            continue;
        }
        if init.is_none() {
            init = Some(fs::read("/proc/1/environ")?);
        }
        let prefix = format!("{name}=");
        if let Some(v) = init
            .as_ref()
            .unwrap()
            .split(|b| *b == 0)
            .find_map(|f| f.strip_prefix(prefix.as_bytes()))
        {
            cmd.env(name, OsString::from(OsStr::from_bytes(v)));
        }
    }
    start_process(cmd, log)
}
fn start_process(mut cmd: Command, log: &Log) -> io::Result<Process> {
    cmd.stdin(Stdio::piped())
        .stdout(Stdio::piped())
        .stderr(Stdio::piped())
        .kill_on_drop(true);
    let parent = std::process::id() as libc::pid_t;
    unsafe {
        cmd.pre_exec(move || {
            if libc::prctl(libc::PR_SET_PDEATHSIG, libc::SIGKILL, 0, 0, 0) != 0 {
                return Err(io::Error::last_os_error());
            }
            if libc::getppid() != parent {
                return Err(io::Error::from_raw_os_error(libc::ESRCH));
            }
            Ok(())
        });
    }
    let mut child = cmd.spawn()?;
    if let Some(pid) = child.id() {
        if let Err(e) = fs::write(format!("/proc/{pid}/oom_score_adj"), "-800") {
            log.write("warn", &format!("notifier oom_score_adj: {e}"));
        }
    }
    let mut stderr = Lines::new(child.stderr.take().unwrap());
    let logger = log.clone();
    tokio::task::spawn_local(async move {
        while let Ok(Some(line)) = stderr.next().await {
            logger.write("warn", &format!("notifier: {line}"));
        }
    });
    Ok(Process {
        input: child.stdin.take().unwrap(),
        output: Lines::new(child.stdout.take().unwrap()),
        child,
    })
}
impl Process {
    async fn invoke(&mut self, request: &Value, log: &Log) -> io::Result<Result<(), String>> {
        let seq = request["seq"]
            .as_u64()
            .ok_or_else(|| io::Error::other("missing seq"))?;
        let mut buf = serde_json::to_vec(request)?;
        buf.push(b'\n');
        self.input.write_all(&buf).await?;
        while let Some(line) = self.output.next().await? {
            match serde_json::from_str::<Reply>(&line) {
                Ok(r) if r.seq == seq => {
                    return Ok(if r.ok {
                        Ok(())
                    } else {
                        Err(r.err.unwrap_or_else(|| "temporary".into()))
                    })
                }
                _ => log.write("warn", &format!("unmatched notifier stdout: {line}")),
            }
        }
        Err(io::Error::other("notifier stdout closed"))
    }
}
type Job = (Value, oneshot::Sender<Result<(), String>>);
pub struct Notifier(mpsc::Sender<Job>);
impl Notifier {
    pub fn start(
        module: &Path,
        clock: Clock,
        locks: Rc<Locks>,
        stats: Stats,
        log: Log,
    ) -> Rc<Self> {
        let module = module.to_owned();
        Self::manage(move |log| spawn(&module, log), clock, locks, stats, log)
    }
    fn manage(
        spawn: impl Fn(&Log) -> io::Result<Process> + 'static,
        clock: Clock,
        locks: Rc<Locks>,
        stats: Stats,
        log: Log,
    ) -> Rc<Self> {
        let (tx, mut rx) = mpsc::channel::<Job>(16);
        tokio::task::spawn_local(async move {
            let mut fails: usize = 0;
            let mut last = HashMap::<String, u64>::new();
            loop {
                if fails != 0 {
                    let delay = [1, 5, 30][(fails - 1).min(2)] * 1000;
                    clock.until(clock.now() + delay).await;
                    stats.borrow_mut().notifier_restarts += 1;
                }
                fails = fails.saturating_add(1);
                let mut p = match spawn(&log) {
                    Ok(p) => p,
                    Err(e) => {
                        report(&stats, &log, &format!("notifier spawn: {e}"));
                        // Fail queued requests even when exec itself is unavailable.
                        while let Ok((_, reply)) = rx.try_recv() {
                            let _ = reply.send(Err("temporary".into()));
                        }
                        if rx.is_closed() {
                            return;
                        }
                        continue;
                    }
                };
                loop {
                    let job = tokio::select! {
                        job=rx.recv()=>job,
                        exit=p.child.wait()=>{report(&stats,&log,&format!("notifier exit: {exit:?}"));break;}
                        line=p.output.next()=>match line {
                            Ok(Some(line))=>{log.write("warn",&format!("unsolicited notifier stdout: {line}"));continue;}
                            _=>{report(&stats,&log,"notifier stdout closed");break;}
                        }
                    };
                    let Some((request, response)) = job else {
                        return;
                    };
                    if response.is_closed() {
                        continue;
                    }
                    let _guard = locks.guard();
                    let pkg = request["m"]["to"].as_str().unwrap_or_default();
                    let now = clock.now();
                    last.retain(|_, ts| now.saturating_sub(*ts) < 200);
                    if let Some(previous) = last.get(pkg) {
                        tokio::time::sleep(Duration::from_millis(
                            (previous + 200).saturating_sub(now),
                        ))
                        .await;
                    }
                    last.insert(pkg.into(), clock.now());
                    let result = match short(10, p.invoke(&request, &log)).await {
                        Ok(r) => r,
                        Err(e) => {
                            report(&stats, &log, &format!("notifier request: {e}"));
                            Err("temporary".into())
                        }
                    };
                    let restart = result.as_ref().is_err_and(|e| !deterministic(e));
                    if !restart {
                        fails = 1;
                    }
                    let _ = response.send(result);
                    if restart {
                        let _ = p.child.kill().await;
                        break;
                    }
                }
            }
        });
        Rc::new(Self(tx))
    }
}
pub fn deterministic(s: &str) -> bool {
    matches!(
        s,
        "no_package"
            | "notifications_disabled"
            | "channel_disabled"
            | "not_allowed"
            | "bad_request"
    )
}
impl Post for Notifier {
    fn post(&self, request: Value) -> LocalFuture<'_, Result<(), String>> {
        Box::pin(async move {
            let (tx, rx) = oneshot::channel();
            self.0
                .send((request, tx))
                .await
                .map_err(|_| "temporary".to_owned())?;
            rx.await.unwrap_or_else(|_| Err("temporary".into()))
        })
    }
}

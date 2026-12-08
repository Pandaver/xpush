use crate::{
    clock::{checked, short, wall, Clock, LocalFuture},
    log::Log,
    state::{report, NotifierStatus, Stats},
    wakelock::Locks,
};
use serde::Deserialize;
use serde_json::Value;
use std::{
    cell::{Cell, RefCell},
    collections::{HashMap, VecDeque},
    ffi::{OsStr, OsString},
    fs::{self, File},
    io,
    os::fd::AsRawFd,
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
    task::JoinHandle,
};
pub(crate) mod files;
use files::{classpath, inherit, install_dex, IconBuffer};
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
    icons: [IconBuffer; 2],
}
fn spawn(dir: &File, target: &Target, log: &Log) -> io::Result<Process> {
    let mut cmd = Command::new("/system/bin/app_process");
    cmd.args(["/system/bin", "xpush.Notifier"])
        .arg(&target.pkg)
        .arg(target.user.to_string())
        .env("CLASSPATH", classpath(dir));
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
    app_identity(&mut cmd, target.uid, dir);
    start_process(cmd, log)
}
fn app_identity(cmd: &mut Command, uid: u32, dir: &File) {
    let dex_dir = dir.as_raw_fd();
    unsafe {
        cmd.pre_exec(move || {
            inherit(dex_dir)?;
            checked(libc::setgroups(0, std::ptr::null()))?;
            checked(libc::setgid(uid))?;
            checked(libc::setuid(uid))
        });
    }
}
fn start_process(mut cmd: Command, log: &Log) -> io::Result<Process> {
    cmd.stdin(Stdio::piped())
        .stdout(Stdio::piped())
        .stderr(Stdio::piped())
        .kill_on_drop(true);
    let parent = std::process::id() as libc::pid_t;
    let (large, large_reader) = IconBuffer::new()?;
    let (small, small_reader) = IconBuffer::new()?;
    let readers = [large_reader.as_raw_fd(), small_reader.as_raw_fd()];
    unsafe {
        cmd.pre_exec(move || {
            for fd in readers {
                inherit(fd)?;
            }
            // Credential changes clear PDEATHSIG, so install it after dropping identity.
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
        icons: [large, small],
        child,
    })
}
impl Process {
    async fn invoke(&mut self, mut request: Value, log: &Log) -> io::Result<Result<(), String>> {
        let seq = request["seq"]
            .as_u64()
            .ok_or_else(|| io::Error::other("missing seq"))?;
        self.icons[0].prepare(&mut request, "icon_path");
        self.icons[1].prepare(&mut request, "small_icon_path");
        let mut buf = serde_json::to_vec(&request)?;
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
#[derive(Clone, Debug, PartialEq, Eq)]
struct Target {
    pkg: String,
    user: u32,
    uid: u32,
}

fn package_uid(packages: &str, pkg: &str, user: u32) -> Result<u32, &'static str> {
    for line in packages.lines() {
        let mut fields = line.split_ascii_whitespace();
        if fields.next() != Some(pkg) {
            continue;
        }
        let id: u32 = fields
            .next()
            .and_then(|s| s.parse().ok())
            .ok_or("temporary")?;
        if !(10_000..100_000).contains(&id) {
            return Err("not_allowed");
        }
        return user
            .checked_mul(100_000)
            .and_then(|base| base.checked_add(id))
            .filter(|uid| *uid <= i32::MAX as u32)
            .ok_or("bad_request");
    }
    Err("no_package")
}

fn destination(request: &Value) -> Result<(&str, u32), &'static str> {
    let m = &request["m"];
    let pkg = m["to"].as_str().ok_or("bad_request")?;
    if pkg.len() > 255
        || !pkg.as_bytes().first().is_some_and(u8::is_ascii_alphabetic)
        || !pkg.contains('.')
        || !pkg.split('.').all(|part| {
            !part.is_empty() && part.bytes().all(|c| c.is_ascii_alphanumeric() || c == b'_')
        })
    {
        return Err("bad_request");
    }
    let user = match m.get("user_id") {
        None => 0,
        Some(v) => v
            .as_u64()
            .and_then(|n| u32::try_from(n).ok())
            .ok_or("bad_request")?,
    };
    Ok((pkg, user))
}

type Job = (Value, oneshot::Sender<Result<(), String>>);
type Spawn = dyn Fn(&Target, &Log) -> io::Result<Process>;

struct Supervisor {
    spawn: Box<Spawn>,
    clock: Clock,
    locks: Rc<Locks>,
    stats: Stats,
    log: Log,
    last_post: RefCell<HashMap<String, u64>>,
}
impl Supervisor {
    fn launch(&self, target: &Target) -> Option<Process> {
        match (self.spawn)(target, &self.log) {
            Ok(p) => {
                self.stats.borrow_mut().notifiers.push(NotifierStatus {
                    pkg: target.pkg.clone(),
                    user: target.user,
                    uid: target.uid,
                    pid: p.child.id().unwrap(),
                    last_used_at: wall(),
                });
                Some(p)
            }
            Err(e) => {
                report(
                    &self.stats,
                    &self.log,
                    &format!("notifier spawn ({}): {e}", target.pkg),
                );
                None
            }
        }
    }

    async fn pace(&self, pkg: &str) {
        loop {
            let now = self.clock.now();
            let delay = {
                let mut last = self.last_post.borrow_mut();
                last.retain(|_, at| now.saturating_sub(*at) < 200);
                if let Some(at) = last.get(pkg) {
                    at + 200 - now
                } else {
                    last.insert(pkg.to_owned(), now);
                    return;
                }
            };
            tokio::time::sleep(Duration::from_millis(delay)).await;
        }
    }

    async fn worker(&self, target: Target, mut jobs: mpsc::Receiver<Job>, live: Rc<Cell<bool>>) {
        let mut process: Option<Process> = None;
        let mut failures: usize = 0;
        let mut due = 0;
        loop {
            let job = if let Some(p) = &mut process {
                tokio::select! {
                    biased;
                    exit = p.child.wait() => {
                        report(&self.stats, &self.log, &format!("notifier exit ({}): {exit:?}", target.pkg));
                        None
                    }
                    request = jobs.recv() => match request { Some(j) => Some(j), None => break },
                    line = p.output.next() => {
                        if let Ok(Some(line)) = line {
                            self.log.write("warn", &format!("unsolicited notifier stdout: {line}"));
                            continue;
                        }
                        None
                    }
                }
            } else {
                match jobs.recv().await {
                    Some(j) => Some(j),
                    None => break,
                }
            };
            if let Some((request, reply)) = job {
                if reply.is_closed() {
                    continue;
                }
                if self.clock.now() < due {
                    self.clock.until(due).await;
                }
                let _guard = self.locks.guard();
                if process.is_none() {
                    if failures > 0 {
                        self.stats.borrow_mut().notifier_restarts += 1;
                    }
                    process = self.launch(&target);
                    live.set(process.is_some());
                }
                let result = if let Some(p) = &mut process {
                    self.pace(&target.pkg).await;
                    if let Some(entry) = self
                        .stats
                        .borrow_mut()
                        .notifiers
                        .iter_mut()
                        .find(|s| s.pkg == target.pkg && s.user == target.user)
                    {
                        entry.last_used_at = wall();
                    }
                    match short(10, p.invoke(request, &self.log)).await {
                        Ok(result) => result,
                        Err(e) => {
                            report(
                                &self.stats,
                                &self.log,
                                &format!("notifier request ({}): {e}", target.pkg),
                            );
                            Err("temporary".into())
                        }
                    }
                } else {
                    Err("temporary".into())
                };
                let restart = result.as_ref().is_err_and(|s| !deterministic(s));
                let _ = reply.send(result);
                if !restart {
                    failures = 0;
                    continue;
                }
            }
            self.stop(&target, &mut process, &live).await;
            due = self.clock.now() + [1000, 5000, 30000][failures.min(2)];
            failures = failures.saturating_add(1);
        }
        self.stop(&target, &mut process, &live).await;
    }

    async fn stop(&self, target: &Target, process: &mut Option<Process>, live: &Cell<bool>) {
        if let Some(mut p) = process.take() {
            let _ = p.child.kill().await;
            self.stats
                .borrow_mut()
                .notifiers
                .retain(|s| s.pkg != target.pkg || s.user != target.user);
            live.set(false);
        }
    }
}

struct Slot {
    target: Target,
    jobs: mpsc::Sender<Job>,
    worker: JoinHandle<()>,
    live: Rc<Cell<bool>>,
}
impl Slot {
    fn new(target: Target, supervisor: Rc<Supervisor>) -> Self {
        let (jobs, inbox) = mpsc::channel(16);
        let live = Rc::new(Cell::new(false));
        let worker_live = live.clone();
        let identity = target.clone();
        let worker = tokio::task::spawn_local(async move {
            supervisor.worker(identity, inbox, worker_live).await;
        });
        Self {
            target,
            jobs,
            worker,
            live,
        }
    }

    async fn checkout(
        slots: &mut VecDeque<Self>,
        target: Target,
        supervisor: &Rc<Supervisor>,
    ) -> Self {
        if let Some(index) = slots
            .iter()
            .position(|s| s.target.pkg == target.pkg && s.target.user == target.user)
        {
            let slot = slots.remove(index).unwrap();
            if slot.target.uid == target.uid {
                return slot;
            }
            slot.close().await;
        }
        if slots.len() == 4 {
            let oldest = slots.iter().position(|s| !s.live.get()).unwrap_or(0);
            slots.remove(oldest).unwrap().close().await;
        }
        Self::new(target, supervisor.clone())
    }

    async fn close(self) {
        drop(self.jobs);
        let _ = self.worker.await;
    }
}

pub struct Notifier(mpsc::Sender<Job>);
impl Notifier {
    pub fn start(
        module: &Path,
        clock: Clock,
        locks: Rc<Locks>,
        stats: Stats,
        log: Log,
    ) -> io::Result<Rc<Self>> {
        let dir = install_dex(module, Path::new("/data/local/tmp/xpush"))?;
        Ok(Self::manage(
            || fs::read_to_string("/data/system/packages.list"),
            move |target, log| spawn(&dir, target, log),
            clock,
            locks,
            stats,
            log,
        ))
    }

    fn manage(
        packages: impl Fn() -> io::Result<String> + 'static,
        spawn: impl Fn(&Target, &Log) -> io::Result<Process> + 'static,
        clock: Clock,
        locks: Rc<Locks>,
        stats: Stats,
        log: Log,
    ) -> Rc<Self> {
        stats.borrow_mut().notifiers.clear();
        let supervisor = Rc::new(Supervisor {
            spawn: Box::new(spawn),
            clock,
            locks,
            stats,
            log,
            last_post: Default::default(),
        });
        let (tx, mut rx) = mpsc::channel::<Job>(16);
        tokio::task::spawn_local(async move {
            let mut slots = VecDeque::<Slot>::new();
            while let Some((request, reply)) = rx.recv().await {
                if reply.is_closed() {
                    continue;
                }
                let target = destination(&request).and_then(|(pkg, user)| {
                    let data = packages().map_err(|e| {
                        report(
                            &supervisor.stats,
                            &supervisor.log,
                            &format!("packages.list: {e}"),
                        );
                        "temporary"
                    })?;
                    let uid = package_uid(&data, pkg, user)?;
                    Ok(Target {
                        pkg: pkg.to_owned(),
                        user,
                        uid,
                    })
                });
                let target = match target {
                    Ok(t) => t,
                    Err(code) => {
                        let _ = reply.send(Err(code.into()));
                        continue;
                    }
                };
                let slot = Slot::checkout(&mut slots, target, &supervisor).await;
                if slot.jobs.send((request, reply)).await.is_ok() {
                    slots.push_back(slot);
                } else {
                    slot.close().await;
                }
            }
            for slot in slots {
                slot.close().await;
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

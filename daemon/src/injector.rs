use crate::{
    clock::{short, LocalFuture},
    log::Log,
    notifier::files::{classpath, inherit, install_dex},
    wakelock::Locks,
};
use serde_json::Value;
use std::{
    ffi::{OsStr, OsString},
    fs::File,
    io,
    os::fd::AsRawFd,
    os::unix::ffi::OsStrExt,
    path::Path,
    process::Stdio,
    rc::Rc,
};
use tokio::{
    io::{AsyncBufReadExt, AsyncWriteExt, BufReader},
    process::Command,
};

/// Inject delivers a relayed FCM message to its target app. A trait so the
/// delivery pipeline can be unit-tested with a fake.
pub trait Inject {
    fn inject(&self, request: Value) -> LocalFuture<'_, Result<(), String>>;
}

/// Re-injects relayed FCM messages by running xpush.Injector as root
/// (uid 0, no setuid) so the broadcast satisfies c2dm.permission.SEND. One
/// short-lived app_process per message keeps the idle footprint at zero, which
/// matters for the low-power goal; FCM volume is low.
pub struct Injector {
    dir: File,
    locks: Rc<Locks>,
    log: Log,
}

impl Injector {
    pub fn new(module: &Path, locks: Rc<Locks>, log: Log) -> io::Result<Rc<Self>> {
        let dir = install_dex(module, Path::new("/data/local/tmp/xpush"))?;
        Ok(Rc::new(Self { dir, locks, log }))
    }

    async fn run(&self, request: String) -> io::Result<Result<(), String>> {
        let mut cmd = Command::new("/system/bin/app_process");
        cmd.args(["/system/bin", "xpush.Injector"])
            .env("CLASSPATH", classpath(&self.dir));
        inherit_boot_classpaths(&mut cmd);
        let dex_dir = self.dir.as_raw_fd();
        unsafe {
            cmd.pre_exec(move || inherit(dex_dir));
        }
        cmd.stdin(Stdio::piped())
            .stdout(Stdio::piped())
            .stderr(Stdio::null())
            .kill_on_drop(true);
        let mut child = cmd.spawn()?;
        let mut stdin = child.stdin.take().unwrap();
        let mut stdout = BufReader::new(child.stdout.take().unwrap()).lines();
        stdin.write_all(request.as_bytes()).await?;
        stdin.write_all(b"\n").await?;
        stdin.flush().await?;
        drop(stdin);
        let reply = stdout.next_line().await?;
        let _ = child.wait().await;
        match reply {
            Some(line) => Ok(parse_reply(&line)),
            None => Err(io::Error::other("injector produced no reply")),
        }
    }
}

impl Inject for Injector {
    fn inject(&self, request: Value) -> LocalFuture<'_, Result<(), String>> {
        Box::pin(async move {
            let _guard = self.locks.guard();
            let line = serde_json::to_string(&request).map_err(|_| "bad_request".to_string())?;
            short(10, self.run(line)).await.map_err(|e| {
                self.log.write("warn", &format!("injector: {e}"));
                "temporary".to_string()
            })?
        })
    }
}

fn parse_reply(line: &str) -> Result<(), String> {
    match serde_json::from_str::<Value>(line) {
        Ok(v) if v["ok"] == Value::Bool(true) => Ok(()),
        Ok(v) => Err(v["err"].as_str().unwrap_or("inject_failed").to_string()),
        Err(_) => Err("temporary".to_string()),
    }
}

// app_process needs the framework class paths; inherit them from init when the
// daemon's own environment lacks them.
fn inherit_boot_classpaths(cmd: &mut Command) {
    let mut init: Option<Vec<u8>> = None;
    for name in [
        "BOOTCLASSPATH",
        "DEX2OATBOOTCLASSPATH",
        "SYSTEMSERVERCLASSPATH",
    ] {
        if std::env::var_os(name).is_some_and(|v| !v.is_empty()) {
            continue;
        }
        if init.is_none() {
            init = std::fs::read("/proc/1/environ").ok();
        }
        let Some(data) = init.as_ref() else { continue };
        let prefix = format!("{name}=");
        if let Some(v) = data
            .split(|b| *b == 0)
            .find_map(|f| f.strip_prefix(prefix.as_bytes()))
        {
            cmd.env(name, OsString::from(OsStr::from_bytes(v)));
        }
    }
}

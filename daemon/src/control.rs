use crate::fcm::{CredsMode, Pending};
use crate::{
    clock::{short, wall, wall_ms},
    delivery::Delivery,
    state::Stats,
};
use serde_json::{json, Value};
#[cfg(target_os = "android")]
use std::os::android::net::SocketAddrExt;
#[cfg(target_os = "linux")]
use std::os::linux::net::SocketAddrExt;
use std::{
    cell::Cell,
    io::{self, BufRead, Write},
    os::unix::net::{SocketAddr, UnixListener as StdListener, UnixStream as StdStream},
    rc::Rc,
};
use tokio::{
    io::{AsyncBufReadExt, AsyncReadExt, AsyncWriteExt, BufReader},
    net::{UnixListener, UnixStream},
    sync::Semaphore,
};

fn address() -> io::Result<SocketAddr> {
    SocketAddr::from_abstract_name(b"xpushd")
}
pub fn bind() -> io::Result<UnixListener> {
    let listener = StdListener::bind_addr(&address()?)?;
    listener.set_nonblocking(true)?;
    UnixListener::from_std(listener)
}
pub fn client(command: &str) -> io::Result<bool> {
    let mut stream = match StdStream::connect_addr(&address()?) {
        Err(e)
            if command == "status"
                && matches!(
                    e.kind(),
                    io::ErrorKind::ConnectionRefused | io::ErrorKind::NotFound
                ) =>
        {
            println!("{{\"running\":false}}");
            return Ok(true);
        }
        r => r?,
    };
    use std::os::fd::AsRawFd;
    let mut peer: libc::ucred = unsafe { std::mem::zeroed() };
    let mut size = std::mem::size_of_val(&peer) as libc::socklen_t;
    crate::clock::checked(unsafe {
        libc::getsockopt(
            stream.as_raw_fd(),
            libc::SOL_SOCKET,
            libc::SO_PEERCRED,
            (&mut peer as *mut libc::ucred).cast(),
            &mut size,
        )
    })?;
    if peer.uid != 0 {
        return Err(io::Error::other("control server is not root"));
    }
    writeln!(stream, "{command}")?;
    let mut line = String::new();
    std::io::BufReader::new(stream).read_line(&mut line)?;
    let result: Value = serde_json::from_str(&line)?;
    println!("{result}");
    Ok(result["ok"] != false)
}
/// What the control socket works on.
#[derive(Clone)]
pub struct Ctx {
    pub stats: Stats,
    pub delivery: Rc<Delivery>,
    pub bridge: Rc<crate::fcm::Bridge>,
    pub store: Rc<crate::state::Store>,
    pub gms: Rc<crate::gms::State>,
}
async fn handle(stream: UnixStream, ctx: Ctx, serial: Rc<Cell<u64>>) -> io::Result<()> {
    let Ctx {
        stats,
        delivery,
        bridge,
        store,
        gms,
    } = ctx;
    let mut conn = BufReader::new(stream);
    let mut line = String::new();
    {
        let _guard = delivery.locks.guard();
        short(5, async {
            (&mut conn)
                .take(65537)
                .read_line(&mut line)
                .await
                .map(|_| ())
        })
        .await?;
    }
    let cmd = line.trim_end_matches(['\n', '\r']);
    let response = if line.len() > 65536 || !line.ends_with('\n') {
        json!({"ok":false,"err":"bad_request"})
    } else if cmd == "status" {
        let mut v = serde_json::to_value(&*stats.borrow())?;
        v["server_fcm"] = json!(bridge.server_fcm());
        v["fcm"] = bridge.status();
        v
    } else if let Some(body) = cmd.strip_prefix("notify ") {
        match serde_json::from_str::<Value>(body) {
            Ok(m) => {
                let seq = serial.get();
                serial.set(seq.wrapping_add(1));
                let start = delivery.clock.now();
                let outcome = delivery.run(seq, &m, Rc::default()).await;
                let elapsed = delivery.clock.now().saturating_sub(start);
                stats
                    .borrow_mut()
                    .record(0, &m, outcome.clone(), wall_ms(), elapsed);
                match outcome {
                    None => json!({"ok":true}),
                    Some(e) => json!({"ok":false,"err":e}),
                }
            }
            Err(_) => json!({"ok":false,"err":"bad_request"}),
        }
    } else if cmd == "fcm_status" {
        let id = bridge.next_id();
        let answer =
            await_status(&stats, &bridge, id, || bridge.request_status(id), |_| true).await;
        let mut v = answered(answer, &bridge);
        // Let the block follow the fresh status, then report it with GMS's own
        // view of its connection.
        let gen = gms.want_gen.get() + 1;
        gms.want_gen.set(gen);
        bridge.gms_changed.notify_one();
        crate::gms::settle(&gms, gen).await;
        v["gms"] = crate::gms::report(&gms, &store, true).await;
        v
    } else if let Some(on) = match cmd {
        "gms_block_on" => Some(true),
        "gms_block_off" => Some(false),
        _ => None,
    } {
        store.update(|s| s.gms_block = Some(on))?;
        let gen = gms.want_gen.get() + 1;
        gms.want_gen.set(gen);
        bridge.gms_changed.notify_one();
        crate::gms::settle(&gms, gen).await;
        json!({"ok":true,"gms":crate::gms::report(&gms, &store, false).await})
    } else if let Some(mode) = match cmd {
        "fcm_enable" => Some(CredsMode::Enable),
        "fcm_refresh" => Some(CredsMode::Refresh),
        "fcm_resume" => Some(CredsMode::Resume),
        _ => None,
    } {
        let status = bridge.status();
        if bridge.writing.get() {
            json!({"ok":false,"err":"busy"})
        } else if mode == CredsMode::Refresh && status["enabled"] != true {
            // Re-sending credentials is only for a running takeover; turning it on
            // goes through fcm_enable, which the page guards with a consent prompt.
            // The server checks again, in case the takeover was paused meanwhile.
            json!({"ok":false,"err":"not_enabled"})
        } else if mode == CredsMode::Resume && status["has_creds"] != true {
            json!({"ok":false,"err":"no_creds"})
        } else {
            let _writing = Writing::start(&bridge);
            // Read GMS credentials as root and queue them for upload. The token
            // never leaves this process except over the authenticated WS.
            match crate::fcm::read_creds().await {
                Ok(creds) => {
                    let id = bridge.next_id();
                    let answer = await_status(
                        &stats,
                        &bridge,
                        id,
                        || bridge.request(Pending::Enable { creds, mode, id }),
                        |v| v["enabled"] == true || v.get("error").is_some(),
                    )
                    .await;
                    answered(answer, &bridge)
                }
                Err(_) => json!({"ok":false,"err":"read_creds"}),
            }
        }
    } else if cmd == "fcm_disable" {
        if bridge.writing.get() {
            json!({"ok":false,"err":"busy"})
        } else {
            let _writing = Writing::start(&bridge);
            let id = bridge.next_id();
            let answer = await_status(
                &stats,
                &bridge,
                id,
                || bridge.request(Pending::Disable { id }),
                |v| v["enabled"] == false || v.get("error").is_some(),
            )
            .await;
            answered(answer, &bridge)
        }
    } else {
        json!({"ok":false,"err":"bad_request"})
    };
    let mut bytes = serde_json::to_vec(&response)?;
    bytes.push(b'\n');
    let _guard = delivery.locks.guard();
    short(5, conn.get_mut().write_all(&bytes)).await
}
/// The reply to a control command: the server's answer when it came, otherwise
/// the last known status marked unconfirmed.
fn answered(answer: Option<Value>, bridge: &crate::fcm::Bridge) -> Value {
    match answer {
        Some(v) => json!({"ok":true,"confirmed":true,"fcm":v}),
        None => json!({"ok":true,"confirmed":false,"fcm":bridge.status()}),
    }
}

/// Marks a takeover-changing command as in flight; one at a time, since the
/// bridge holds a single pending action.
struct Writing<'a>(&'a crate::fcm::Bridge);
impl<'a> Writing<'a> {
    fn start(bridge: &'a crate::fcm::Bridge) -> Self {
        bridge.writing.set(true);
        Writing(bridge)
    }
}
impl Drop for Writing<'_> {
    fn drop(&mut self) {
        self.0.writing.set(false);
    }
}

/// Runs `send` (which queues frame `id` for the server) and waits up to three
/// seconds for the reply to that frame, so the page sees the result of its own
/// action rather than an earlier one. A server without ids answers untagged;
/// then any fresh reply that satisfies `done` counts. Offline there is nobody
/// to answer: return at once. Returns the answer, or None when unconfirmed.
async fn await_status(
    stats: &Stats,
    bridge: &crate::fcm::Bridge,
    id: u64,
    send: impl FnOnce(),
    done: impl Fn(&Value) -> bool,
) -> Option<Value> {
    let start = bridge.version();
    send();
    if !stats.borrow().connected {
        return None;
    }
    let deadline = tokio::time::Instant::now() + std::time::Duration::from_secs(3);
    loop {
        let notified = bridge.updated.notified();
        tokio::pin!(notified);
        notified.as_mut().enable();
        if let Some(v) = bridge.reply(id) {
            // Our own answer, even if a later frame already replaced the status.
            return Some(v);
        }
        // A server that does not echo ids: any fresh reply that fits counts.
        let v = bridge.status();
        if !bridge.server_ids() && bridge.version() > start && done(&v) {
            return Some(v);
        }
        if tokio::time::timeout_at(deadline, notified).await.is_err() {
            return None;
        }
    }
}
pub async fn serve(listener: UnixListener, ctx: Ctx) -> io::Result<()> {
    let serial = Rc::new(Cell::new(wall() * 1000));
    let slots = std::sync::Arc::new(Semaphore::new(16));
    loop {
        let (stream, _) = listener.accept().await?;
        if !stream.peer_cred().is_ok_and(|peer| peer.uid() == 0) {
            continue;
        }
        let Ok(slot) = slots.clone().try_acquire_owned() else {
            continue;
        };
        let (ctx, serial) = (ctx.clone(), serial.clone());
        tokio::task::spawn_local(async move {
            let _slot = slot;
            let _ = handle(stream, ctx, serial).await;
        });
    }
}

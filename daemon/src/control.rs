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
async fn handle(
    stream: UnixStream,
    stats: Stats,
    delivery: Rc<Delivery>,
    serial: Rc<Cell<u64>>,
    bridge: Rc<crate::fcm::Bridge>,
) -> io::Result<()> {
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
        serde_json::to_value(&*stats.borrow())?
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
        bridge.request_status();
        json!({"ok":true,"fcm":bridge.status()})
    } else if cmd == "fcm_enable" || cmd == "fcm_refresh" {
        // Read GMS credentials as root and queue them for upload. The token
        // never leaves this process except over the authenticated WS.
        match crate::fcm::read_creds().await {
            Ok(creds) => {
                bridge.request(crate::fcm::Pending::Enable(creds));
                json!({"ok":true})
            }
            Err(_) => json!({"ok":false,"err":"read_creds"}),
        }
    } else if cmd == "fcm_disable" {
        bridge.request(crate::fcm::Pending::Disable);
        json!({"ok":true})
    } else {
        json!({"ok":false,"err":"bad_request"})
    };
    let mut bytes = serde_json::to_vec(&response)?;
    bytes.push(b'\n');
    let _guard = delivery.locks.guard();
    short(5, conn.get_mut().write_all(&bytes)).await
}
pub async fn serve(
    listener: UnixListener,
    stats: Stats,
    delivery: Rc<Delivery>,
    bridge: Rc<crate::fcm::Bridge>,
) -> io::Result<()> {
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
        let (stats, delivery, serial, bridge) = (
            stats.clone(),
            delivery.clone(),
            serial.clone(),
            bridge.clone(),
        );
        tokio::task::spawn_local(async move {
            let _slot = slot;
            let _ = handle(stream, stats, delivery, serial, bridge).await;
        });
    }
}

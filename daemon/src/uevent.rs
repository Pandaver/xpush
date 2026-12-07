use crate::{
    clock::boot,
    netmon::{Event, Netlink},
};
use std::{
    io,
    os::fd::{AsRawFd, RawFd},
};
use tokio::sync::broadcast;

// The Android driver emits KOBJ_CHANGE on its "timers" class device. Resolve the
// sysfs symlink once so unrelated sensor and power events are dropped in-kernel.
fn filter(fd: RawFd, prefix: &[u8]) -> io::Result<()> {
    const JEQ: u16 = 0x15;
    const RET: u16 = 0x06;
    const LOAD_WORD: u16 = 0x20;
    const LOAD_BYTE: u16 = 0x30;
    let ins = |code, jt, jf, k| libc::sock_filter { code, jt, jf, k };
    let mut program = Vec::new();
    let mut offset = 0;
    while offset < prefix.len() {
        let (op, value, width) = match prefix.get(offset..offset + 4) {
            Some(bytes) => (LOAD_WORD, u32::from_be_bytes(bytes.try_into().unwrap()), 4),
            None => (LOAD_BYTE, prefix[offset] as u32, 1),
        };
        program.extend([
            ins(op, 0, 0, offset as u32),
            ins(JEQ, 1, 0, value),
            ins(RET, 0, 0, 0),
        ]);
        offset += width;
    }
    program.push(ins(RET, 0, 0, u32::MAX));
    let descriptor = libc::sock_fprog {
        len: program.len() as _,
        filter: program.as_mut_ptr(),
    };
    crate::clock::checked(unsafe {
        libc::setsockopt(
            fd,
            libc::SOL_SOCKET,
            libc::SO_ATTACH_FILTER,
            (&descriptor as *const libc::sock_fprog).cast(),
            std::mem::size_of_val(&descriptor) as _,
        )
    })
}
pub fn open(log: &crate::log::Log) -> io::Result<Netlink> {
    use std::os::unix::ffi::OsStrExt;
    let sock = Netlink::open(libc::NETLINK_KOBJECT_UEVENT, 1)?;
    let mut prefix = b"change@".to_vec();
    if let Ok(path) = std::fs::canonicalize("/sys/class/xt_idletimer/timers") {
        if let Ok(relative) = path.strip_prefix("/sys") {
            prefix.push(b'/');
            prefix.extend_from_slice(relative.as_os_str().as_bytes());
            prefix.push(0);
        }
    }
    if let Err(e) = filter(sock.as_raw_fd(), &prefix) {
        log.write("warn", &format!("uevent socket filter: {e}"));
    }
    Ok(sock)
}
fn active(data: &[u8]) -> Option<Event> {
    let mut subsystem = false;
    let mut active = false;
    let mut label = None;
    for field in data.split(|b| *b == 0) {
        match field {
            b"SUBSYSTEM=xt_idletimer" => subsystem = true,
            b"STATE=active" => active = true,
            _ => {
                if let Some(v) = field.strip_prefix(b"INTERFACE=") {
                    label = Some(std::str::from_utf8(v).ok().and_then(|s| s.parse().ok()));
                }
            }
        }
    }
    if subsystem && active {
        label.map(Event::Radio)
    } else {
        None
    }
}
pub async fn listen(
    sock: Netlink,
    events: broadcast::Sender<Event>,
    stats: &crate::state::Stats,
) -> io::Result<()> {
    let mut last = None;
    loop {
        let p = match sock.packet().await {
            Err(e) if e.raw_os_error() == Some(libc::ENOBUFS) => {
                let _ = events.send(Event::RadioLost);
                continue;
            }
            r => r?,
        };
        if let Some(Event::Radio(id)) = active(&p) {
            let now = boot();
            stats.borrow_mut().radio.received(id, now);
            let key = (now / 1000, id);
            if last.replace(key) != Some(key) {
                let _ = events.send(Event::Radio(id));
            }
        }
    }
}
#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn kernel_filter_uses_resolved_device_and_action() {
        let (reader, writer) = std::os::unix::net::UnixDatagram::pair().unwrap();
        reader.set_nonblocking(true).unwrap();
        filter(reader.as_raw_fd(), b"change@/devices/test/timers\0").unwrap();
        for (packet, pass) in [
            ("change@/devices/test/timers\0STATE=active\0", true),
            ("change@/devices/test/timers2\0STATE=active\0", false),
            ("change@/devices/test/power\0", false),
            ("add@/devices/test/timers\0", false),
        ] {
            writer.send(packet.as_bytes()).unwrap();
            let mut buf = [0; 256];
            if pass {
                assert_eq!(reader.recv(&mut buf).unwrap(), packet.len());
            } else {
                assert_eq!(
                    reader.recv(&mut buf).unwrap_err().kind(),
                    io::ErrorKind::WouldBlock
                );
            }
        }
    }
    #[test]
    fn accepts_only_active_kernel_idletimer_payloads() {
        assert!(matches!(
            active(b"change@/test\0SUBSYSTEM=xt_idletimer\0STATE=active\0INTERFACE=317\0"),
            Some(Event::Radio(Some(317)))
        ));
        assert!(matches!(
            active(b"SUBSYSTEM=xt_idletimer\0STATE=active\0INTERFACE=unknown\0"),
            Some(Event::Radio(None))
        ));
        assert!(active(b"SUBSYSTEM=xt_idletimer\0STATE=inactive\0INTERFACE=317\0").is_none());
        assert!(active(b"SUBSYSTEM=net\0STATE=active\0INTERFACE=317\0").is_none());
    }
}

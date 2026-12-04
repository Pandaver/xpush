use crate::clock::{checked, owned};
use std::{
    fs, io,
    os::fd::{AsRawFd, OwnedFd, RawFd},
    rc::Rc,
    sync::Arc,
    thread,
};
pub trait Monitor {
    fn watch(&self, fd: RawFd) -> io::Result<()>;
}
pub struct Handoff {
    epoll: Arc<OwnedFd>,
    stop: OwnedFd,
    thread: Option<thread::JoinHandle<()>>,
}
fn add(ep: RawFd, fd: RawFd, flags: i32, tag: u64) -> io::Result<()> {
    let mut event = libc::epoll_event {
        events: flags as _,
        u64: tag,
    };
    checked(unsafe { libc::epoll_ctl(ep, libc::EPOLL_CTL_ADD, fd, &mut event) })
}
impl Handoff {
    pub fn start(alarm: RawFd) -> io::Result<Rc<Self>> {
        let epoll = Arc::new(owned(unsafe { libc::epoll_create1(libc::EPOLL_CLOEXEC) })?);
        let stop = owned(unsafe { libc::eventfd(0, libc::EFD_CLOEXEC) })?;
        add(epoll.as_raw_fd(), stop.as_raw_fd(), libc::EPOLLIN, 0)?;
        add(
            epoll.as_raw_fd(),
            alarm,
            libc::EPOLLIN | libc::EPOLLET | libc::EPOLLWAKEUP,
            1,
        )?;
        let ep = epoll.clone();
        let thread = thread::Builder::new()
            .name("xpushd-rx".into())
            .spawn(move || {
                let mut events = [libc::epoll_event { events: 0, u64: 0 }; 4];
                let mut warned = false;
                loop {
                    let n = unsafe { libc::epoll_wait(ep.as_raw_fd(), events.as_mut_ptr(), 4, -1) };
                    if n < 0 {
                        if io::Error::last_os_error().kind() == io::ErrorKind::Interrupted {
                            continue;
                        }
                        panic!("epoll_wait: {}", io::Error::last_os_error());
                    }
                    if events[..n as usize].iter().any(|e| e.u64 == 0) {
                        break;
                    }
                    if let Err(e) = fs::write("/sys/power/wake_lock", b"xpushd_rx 5000000000") {
                        if !warned {
                            eprintln!("xpushd_rx: {e}");
                            warned = true;
                        }
                    }
                }
            })?;
        Ok(Rc::new(Self {
            epoll,
            stop,
            thread: Some(thread),
        }))
    }
}
impl Monitor for Handoff {
    fn watch(&self, fd: RawFd) -> io::Result<()> {
        // EPOLL_CTL_ADD follows the socket's open file description until its last close.
        add(
            self.epoll.as_raw_fd(),
            fd,
            libc::EPOLLIN | libc::EPOLLET | libc::EPOLLWAKEUP,
            1,
        )
    }
}
impl Drop for Handoff {
    fn drop(&mut self) {
        let one = 1u64;
        unsafe {
            libc::write(self.stop.as_raw_fd(), (&one as *const u64).cast(), 8);
        }
        if let Some(t) = self.thread.take() {
            let _ = t.join();
        }
    }
}

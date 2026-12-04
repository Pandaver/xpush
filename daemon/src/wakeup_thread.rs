use crate::clock::{checked, owned};
use std::{
    fs,
    future::Future,
    io,
    os::fd::{AsRawFd, OwnedFd, RawFd},
    rc::Rc,
    sync::{Arc, Mutex},
    thread,
};
pub trait Monitor {
    fn watch(&self, fd: RawFd) -> io::Result<()>;
}
pub struct Handoff {
    epoll: Arc<OwnedFd>,
    rx: Arc<RxLock>,
    stop: OwnedFd,
    thread: Option<thread::JoinHandle<()>>,
}
struct RxLock {
    held: Mutex<bool>,
    notify: tokio::sync::Notify,
    lock_path: std::path::PathBuf,
    unlock_path: std::path::PathBuf,
}
impl RxLock {
    fn hold(&self) -> io::Result<()> {
        let mut held = self.held.lock().unwrap();
        fs::write(&self.lock_path, b"xpushd_rx 5000000000")?;
        *held = true;
        self.notify.notify_one();
        Ok(())
    }
    fn release(&self) {
        let mut held = self.held.lock().unwrap();
        if *held {
            if let Err(e) = fs::write(&self.unlock_path, b"xpushd_rx") {
                eprintln!("xpushd_rx unlock: {e}");
            }
            *held = false;
        }
    }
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
        Self::with_lock(
            alarm,
            Arc::new(RxLock {
                held: Mutex::new(false),
                notify: Default::default(),
                lock_path: "/sys/power/wake_lock".into(),
                unlock_path: "/sys/power/wake_unlock".into(),
            }),
        )
    }

    fn with_lock(alarm: RawFd, rx: Arc<RxLock>) -> io::Result<Rc<Self>> {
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
        let thread_lock = rx.clone();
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
                    if let Err(e) = thread_lock.hold() {
                        if !warned {
                            eprintln!("xpushd_rx: {e}");
                            warned = true;
                        }
                    }
                }
            })?;
        Ok(Rc::new(Self {
            epoll,
            rx,
            stop,
            thread: Some(thread),
        }))
    }

    pub async fn drive<F: Future>(
        &self,
        locks: &Rc<crate::wakelock::Locks>,
        services: F,
    ) -> F::Output {
        tokio::pin!(services);
        loop {
            tokio::select! {
                biased;
                _ = self.rx.notify.notified() => {}
                result = &mut services => return result,
            }
            // A monitor edge can arrive before or after Tokio observes the same fd.
            // Take over first, then poll the services and their ready local tasks.
            let guard = locks.guard();
            let transferred = guard.held();
            if transferred {
                self.rx.release();
            }
            tokio::select! {
                biased;
                result = &mut services => return result,
                _ = tokio::task::yield_now() => {}
            }
            if !transferred {
                self.rx.release();
            }
        }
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
        self.rx.release();
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::{
        log::Log,
        tests::Temp,
        wakelock::{Locks, Power},
    };
    use std::{cell::Cell, io::Write, os::unix::net::UnixStream, task::Poll, time::Duration};

    struct WorkLock {
        held: Rc<Cell<bool>>,
        rx: Arc<RxLock>,
    }
    impl Power for WorkLock {
        fn hold(&self) -> io::Result<()> {
            assert_eq!(fs::read(&self.rx.lock_path)?, b"xpushd_rx 5000000000");
            assert!(!self.rx.unlock_path.exists());
            self.held.set(true);
            Ok(())
        }
        fn release(&self) -> io::Result<()> {
            assert_eq!(fs::read(&self.rx.unlock_path)?, b"xpushd_rx");
            self.held.set(false);
            Ok(())
        }
    }

    #[tokio::test(flavor = "current_thread")]
    async fn epoll_edge_transfers_rx_lock_before_work_lock_is_dropped() {
        let dir = Temp::new();
        let rx = Arc::new(RxLock {
            held: Mutex::new(false),
            notify: Default::default(),
            lock_path: dir.0.join("wake_lock"),
            unlock_path: dir.0.join("wake_unlock"),
        });
        let (reader, mut writer) = UnixStream::pair().unwrap();
        let monitor = Handoff::with_lock(reader.as_raw_fd(), rx.clone()).unwrap();
        let held = Rc::new(Cell::new(false));
        let locks = Locks::new(
            WorkLock {
                held: held.clone(),
                rx: rx.clone(),
            },
            Log::new(&dir.0, "warn").unwrap(),
        );
        writer.write_all(b"edge").unwrap();
        let work = std::future::poll_fn(|_| {
            if !rx.unlock_path.exists() {
                return Poll::Pending;
            }
            assert!(held.get());
            Poll::Ready(())
        });
        tokio::time::timeout(Duration::from_secs(2), monitor.drive(&locks, work))
            .await
            .unwrap();
        assert!(!held.get());
    }
}

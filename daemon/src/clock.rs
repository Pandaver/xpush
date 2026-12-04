use std::{
    cell::{Cell, RefCell},
    collections::BTreeMap,
    future::Future,
    io,
    os::fd::{AsRawFd, FromRawFd, OwnedFd, RawFd},
    pin::Pin,
    rc::Rc,
    time::{Duration, SystemTime, UNIX_EPOCH},
};
use tokio::{io::unix::AsyncFd, sync::oneshot};

pub type LocalFuture<'a, T> = Pin<Box<dyn Future<Output = T> + 'a>>;
pub fn wall() -> u64 {
    wall_ms() / 1000
}
pub fn wall_ms() -> u64 {
    SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .unwrap_or_default()
        .as_millis() as u64
}
pub fn boot() -> u64 {
    let mut t = libc::timespec {
        tv_sec: 0,
        tv_nsec: 0,
    };
    assert_eq!(
        unsafe { libc::clock_gettime(libc::CLOCK_BOOTTIME, &mut t) },
        0
    );
    t.tv_sec as u64 * 1000 + t.tv_nsec as u64 / 1_000_000
}
pub fn owned(fd: RawFd) -> io::Result<OwnedFd> {
    if fd < 0 {
        Err(io::Error::last_os_error())
    } else {
        Ok(unsafe { OwnedFd::from_raw_fd(fd) })
    }
}
pub fn checked(rc: i32) -> io::Result<()> {
    if rc < 0 {
        Err(io::Error::last_os_error())
    } else {
        Ok(())
    }
}
pub fn readable(fd: OwnedFd) -> io::Result<AsyncFd<OwnedFd>> {
    // OwnedFd stays open and is exclusively owned by the registration.
    unsafe { AsyncFd::register_with_interest(fd, tokio::io::Interest::READABLE) }
        .map_err(Into::into)
}

pub trait Deadlines {
    fn now(&self) -> u64;
    fn until(&self, when: u64) -> LocalFuture<'_, ()>;
}
pub type Clock = Rc<dyn Deadlines>;
pub struct Alarm {
    fd: AsyncFd<OwnedFd>,
    entries: RefCell<BTreeMap<(u64, u64), oneshot::Sender<()>>>,
    armed: Cell<Option<u64>>,
    serial: Cell<u64>,
    pub name: &'static str,
}
impl Alarm {
    pub fn open() -> io::Result<Rc<Self>> {
        let create = |kind| {
            owned(unsafe { libc::timerfd_create(kind, libc::TFD_NONBLOCK | libc::TFD_CLOEXEC) })
        };
        let (fd, name) = match create(libc::CLOCK_BOOTTIME_ALARM) {
            Ok(fd) => (fd, "boottime_alarm"),
            Err(_) => (create(libc::CLOCK_BOOTTIME)?, "boottime"),
        };
        Ok(Rc::new(Self {
            fd: readable(fd)?,
            entries: Default::default(),
            armed: Cell::new(None),
            serial: Cell::new(0),
            name,
        }))
    }
    pub fn raw(&self) -> RawFd {
        self.fd.as_raw_fd()
    }
    fn program(&self) {
        let due = self.entries.borrow().keys().next().map(|k| k.0);
        if due == self.armed.get() {
            return;
        }
        let mut spec: libc::itimerspec = unsafe { std::mem::zeroed() };
        if let Some(ms) = due {
            spec.it_value.tv_sec = (ms / 1000) as _;
            spec.it_value.tv_nsec = ((ms % 1000) * 1_000_000) as _;
        }
        // A broken scheduler must cause a supervised restart.
        checked(unsafe {
            libc::timerfd_settime(
                self.raw(),
                libc::TFD_TIMER_ABSTIME,
                &spec,
                std::ptr::null_mut(),
            )
        })
        .expect("timerfd_settime");
        self.armed.set(due);
    }
    pub async fn drive(&self) -> io::Result<()> {
        loop {
            let mut ready = self.fd.readable().await?;
            match ready.try_io(|fd| {
                let mut expirations = 0u64;
                checked(unsafe {
                    libc::read(fd.as_raw_fd(), (&mut expirations as *mut u64).cast(), 8)
                } as i32)
            }) {
                Ok(result) => result?,
                Err(_) => continue,
            }
            self.armed.set(None);
            let now = boot();
            let mut entries = self.entries.borrow_mut();
            while entries.first_key_value().is_some_and(|(k, _)| k.0 <= now) {
                let (_, tx) = entries.pop_first().unwrap();
                let _ = tx.send(());
            }
            drop(entries);
            self.program();
        }
    }
}
struct Registration<'a>(&'a Alarm, (u64, u64));
impl Drop for Registration<'_> {
    fn drop(&mut self) {
        self.0.entries.borrow_mut().remove(&self.1);
        self.0.program();
    }
}
impl Deadlines for Alarm {
    fn now(&self) -> u64 {
        boot()
    }
    fn until(&self, when: u64) -> LocalFuture<'_, ()> {
        Box::pin(async move {
            if when <= boot() {
                return;
            }
            let key = (when, self.serial.get());
            self.serial.set(key.1.wrapping_add(1));
            let (tx, rx) = oneshot::channel();
            self.entries.borrow_mut().insert(key, tx);
            let _registration = Registration(self, key);
            self.program();
            let _ = rx.await;
        })
    }
}
pub async fn short<T>(secs: u64, f: impl Future<Output = io::Result<T>>) -> io::Result<T> {
    tokio::time::timeout(Duration::from_secs(secs), f)
        .await
        .map_err(|_| io::Error::new(io::ErrorKind::TimedOut, "deadline exceeded"))?
}
pub async fn optional<T>(f: Option<impl Future<Output = T>>) -> T {
    match f {
        Some(f) => f.await,
        None => std::future::pending().await,
    }
}

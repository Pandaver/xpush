use crate::{clock::boot, log::Log};
use std::{
    cell::{Cell, RefCell},
    fs, io,
    rc::Rc,
};
pub trait Power {
    fn hold(&self) -> io::Result<()>;
    fn release(&self) -> io::Result<()>;
}
pub struct SysPower;
impl Power for SysPower {
    fn hold(&self) -> io::Result<()> {
        fs::write("/sys/power/wake_lock", b"xpushd 30000000000")
    }
    fn release(&self) -> io::Result<()> {
        fs::write("/sys/power/wake_unlock", b"xpushd")
    }
}
pub struct Locks {
    power: Box<dyn Power>,
    refs: Cell<usize>,
    last: Cell<u64>,
    error: RefCell<Option<io::ErrorKind>>,
    log: Log,
}
pub struct Guard(Rc<Locks>);
impl Guard {
    pub fn held(&self) -> bool {
        self.0.error.borrow().is_none()
    }
}
impl Locks {
    pub fn new(power: impl Power + 'static, log: Log) -> Rc<Self> {
        Rc::new(Self {
            power: Box::new(power),
            refs: Cell::new(0),
            last: Cell::new(0),
            error: Default::default(),
            log,
        })
    }
    pub fn guard(self: &Rc<Self>) -> Guard {
        let now = boot();
        // Renew only at a work boundary when overlapping operations share the lock.
        if self.refs.get() == 0 || now.saturating_sub(self.last.get()) >= 10_000 {
            let r = self.power.hold();
            self.last.set(now);
            if let Err(e) = r {
                if self.error.replace(Some(e.kind())) != Some(e.kind()) {
                    self.log.write("warn", &format!("wake_lock: {e}"));
                }
            } else {
                self.error.replace(None);
            }
        }
        self.refs.set(self.refs.get() + 1);
        Guard(self.clone())
    }
}
impl Drop for Guard {
    fn drop(&mut self) {
        self.0.refs.set(self.0.refs.get() - 1);
        if self.0.refs.get() == 0 && self.0.error.borrow().is_none() {
            if let Err(e) = self.0.power.release() {
                self.0.log.write("warn", &format!("wake_unlock: {e}"));
            }
        }
    }
}

use crate::clock::wall;
use std::{
    fs::{self, OpenOptions},
    io::{self, Write},
    path::{Path, PathBuf},
    rc::Rc,
};

#[derive(Clone)]
pub struct Log {
    path: Rc<PathBuf>,
    level: u8,
}
impl Log {
    pub fn new(dir: &Path, level: &str) -> io::Result<Self> {
        let level = match level {
            "debug" => 0,
            "info" => 1,
            "warn" => 2,
            "error" => 3,
            _ => return Err(io::Error::other("invalid log_level")),
        };
        Ok(Self {
            path: Rc::new(dir.join("xpushd.log")),
            level,
        })
    }
    pub fn write(&self, level: &str, message: &str) {
        if (match level {
            "debug" => 0,
            "info" => 1,
            "warn" => 2,
            _ => 3,
        }) < self.level
        {
            return;
        }
        let entry = format!(
            "{} {} {}\n",
            wall(),
            level,
            message
                .chars()
                .take(2048)
                .map(|c| if c.is_control() { ' ' } else { c })
                .collect::<String>()
        );
        let append = || -> io::Result<()> {
            if fs::metadata(&*self.path).is_ok_and(|m| m.len() + entry.len() as u64 > 1024 * 1024) {
                fs::rename(&*self.path, self.path.with_extension("log.1"))?;
            }
            OpenOptions::new()
                .append(true)
                .create(true)
                .open(&*self.path)?
                .write_all(entry.as_bytes())
        };
        if let Err(e) = append() {
            eprintln!("log: {e}");
        }
    }
}

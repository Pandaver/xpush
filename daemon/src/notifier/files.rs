use crate::clock::{checked, owned};
use serde_json::Value;
use std::{
    fs::{self, File, OpenOptions, Permissions},
    io::{self, Read, Write},
    os::{
        fd::{AsRawFd, RawFd},
        unix::fs::{FileExt, MetadataExt, OpenOptionsExt, PermissionsExt},
    },
    path::{Path, PathBuf},
};

fn fd_path(file: &File) -> PathBuf {
    format!("/proc/self/fd/{}", file.as_raw_fd()).into()
}

// Pin the root-owned directory: the parent /data/local/tmp is writable by shell.
pub(super) fn install_dex(module: &Path, dest: &Path) -> io::Result<File> {
    match fs::create_dir(dest) {
        Err(e) if e.kind() == io::ErrorKind::AlreadyExists => {}
        r => r?,
    }
    let dir = OpenOptions::new()
        .read(true)
        .custom_flags(libc::O_NOFOLLOW | libc::O_DIRECTORY)
        .open(dest)?;
    let meta = dir.metadata()?;
    if meta.uid() != 0 || meta.mode() & 0o022 != 0 {
        return Err(io::Error::other("untrusted notifier directory"));
    }
    if meta.gid() != 0 {
        checked(unsafe { libc::fchown(dir.as_raw_fd(), 0, 0) })?;
    }
    if meta.mode() & 0o7777 != 0o755 {
        dir.set_permissions(Permissions::from_mode(0o755))?;
    }
    let base = fd_path(&dir);
    let path = base.join("notifier.dex");
    let bytes = fs::read(module.join("notifier.dex"))?;
    if let Ok(meta) = fs::symlink_metadata(&path) {
        if meta.is_file()
            && meta.uid() == 0
            && meta.nlink() == 1
            && meta.mode() & 0o022 == 0
            && meta.len() == bytes.len() as u64
            && fs::read(&path)? == bytes
        {
            if meta.gid() != 0 || meta.mode() & 0o7777 != 0o444 {
                let file = File::open(&path)?;
                checked(unsafe { libc::fchown(file.as_raw_fd(), 0, 0) })?;
                file.set_permissions(Permissions::from_mode(0o444))?;
            }
            return Ok(dir);
        }
    }
    let tmp = base.join("notifier.dex.new");
    match fs::remove_file(&tmp) {
        Err(e) if e.kind() == io::ErrorKind::NotFound => {}
        r => r?,
    }
    let mut output = File::create_new(&tmp)?;
    output.write_all(&bytes)?;
    checked(unsafe { libc::fchown(output.as_raw_fd(), 0, 0) })?;
    output.set_permissions(Permissions::from_mode(0o444))?;
    output.sync_all()?;
    fs::rename(tmp, path)?;
    dir.sync_all()?;
    Ok(dir)
}

pub(super) fn classpath(dir: &File) -> PathBuf {
    fd_path(dir).join("notifier.dex")
}

// Only the read-only handle survives exec. Each child has its own two buffers.
pub(super) struct IconBuffer {
    writer: File,
    path: PathBuf,
}
impl IconBuffer {
    pub(super) fn new() -> io::Result<(Self, File)> {
        let fd = owned(unsafe {
            libc::syscall(
                libc::SYS_memfd_create,
                c"xpush-icon".as_ptr(),
                libc::MFD_CLOEXEC,
            ) as i32
        })?;
        let writer = File::from(fd);
        writer.set_permissions(Permissions::from_mode(0o444))?;
        let reader = File::open(fd_path(&writer))?;
        Ok((
            Self {
                writer,
                path: fd_path(&reader),
            },
            reader,
        ))
    }
    pub(super) fn prepare(&self, request: &mut Value, key: &str) {
        let Some(path) = request[key].as_str() else {
            return;
        };
        let copy = || -> io::Result<()> {
            let mut bytes = Vec::new();
            File::open(path)?.take(65537).read_to_end(&mut bytes)?;
            if bytes.len() > 65536 {
                return Err(io::Error::other("oversized cached icon"));
            }
            self.writer.set_len(0)?;
            self.writer.write_all_at(&bytes, 0)
        };
        if copy().is_ok() {
            request[key] = serde_json::json!(self.path);
        } else {
            request.as_object_mut().unwrap().remove(key);
        }
    }
}

pub(super) fn inherit(fd: RawFd) -> io::Result<()> {
    checked(unsafe { libc::fcntl(fd, libc::F_SETFD, 0) })
}

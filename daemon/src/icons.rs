use base64::{engine::general_purpose::STANDARD, Engine};
use sha2::{Digest, Sha256};
use std::{
    cell::RefCell,
    collections::VecDeque,
    fs::{self, File, FileTimes},
    io,
    path::{Path, PathBuf},
    time::SystemTime,
};
const MAX_BYTES: u64 = 10 * 1024 * 1024;
pub fn normalize(s: &str) -> Option<String> {
    (s.len() == 64 && s.bytes().all(|v| v.is_ascii_hexdigit())).then(|| s.to_ascii_lowercase())
}
struct Entry {
    sha: String,
    size: u64,
}
pub struct Icons {
    dir: PathBuf,
    lru: RefCell<VecDeque<Entry>>,
}
impl Icons {
    pub fn open(dir: PathBuf) -> io::Result<Self> {
        fs::create_dir_all(&dir)?;
        let mut entries = vec![];
        for entry in fs::read_dir(&dir)? {
            let entry = entry?;
            let name = entry.file_name();
            let Some(sha) = name
                .to_str()
                .and_then(|s| s.strip_suffix(".png"))
                .and_then(normalize)
            else {
                continue;
            };
            if !entry.file_type()?.is_file() {
                continue;
            }
            let meta = entry.metadata()?;
            entries.push((meta.modified()?, sha, meta.len()));
        }
        entries.sort();
        let cache = Self {
            dir,
            lru: RefCell::new(
                entries
                    .into_iter()
                    .map(|(_, sha, size)| Entry { sha, size })
                    .collect(),
            ),
        };
        cache.trim()?;
        Ok(cache)
    }
    fn trim(&self) -> io::Result<()> {
        let mut q = self.lru.borrow_mut();
        let mut bytes: u64 = q.iter().map(|v| v.size).sum();
        while q.len() > 200 || bytes > MAX_BYTES {
            let oldest = q.front().unwrap();
            let path = self.dir.join(format!("{}.png", oldest.sha));
            match fs::remove_file(path) {
                Err(e) if e.kind() == io::ErrorKind::NotFound => {}
                r => r?,
            }
            bytes -= q.pop_front().unwrap().size;
        }
        Ok(())
    }
    fn path(&self, sha: &str) -> Option<PathBuf> {
        Some(self.dir.join(format!("{}.png", normalize(sha)?)))
    }
    pub fn get(&self, sha: &str) -> Option<PathBuf> {
        let path = self.path(sha)?;
        let mut q = self.lru.borrow_mut();
        let pos = q.iter().position(|v| v.sha == sha)?;
        if !path.is_file() {
            q.remove(pos);
            return None;
        }
        if pos + 1 != q.len() {
            let entry = q.remove(pos)?;
            q.push_back(entry);
            let _ = File::open(&path)
                .and_then(|f| f.set_times(FileTimes::new().set_modified(SystemTime::now())));
        }
        Some(path)
    }
    pub fn put(&self, sha: &str, png: &str) -> io::Result<Option<PathBuf>> {
        let Some(path) = self.path(sha) else {
            return Ok(None);
        };
        if png.len() > 65536usize.div_ceil(3) * 4 {
            return Ok(None);
        }
        let Ok(bytes) = STANDARD.decode(png) else {
            return Ok(None);
        };
        if bytes.len() > 65536 || format!("{:x}", Sha256::digest(&bytes)) != sha {
            return Ok(None);
        }
        self.install(&path, &bytes)?;
        let mut q = self.lru.borrow_mut();
        q.retain(|v| v.sha != sha);
        q.push_back(Entry {
            sha: sha.into(),
            size: bytes.len() as u64,
        });
        drop(q);
        self.trim()?;
        Ok(Some(path))
    }
    fn install(&self, path: &Path, bytes: &[u8]) -> io::Result<()> {
        let tmp = path.with_extension("part");
        fs::write(&tmp, bytes)?;
        fs::rename(tmp, path)
    }
}

//! Thaw a (likely frozen) FCM target app so its push receiver actually runs.
//!
//! Root-user devices commonly run background-freezer modules (NoActive, Ice
//! Box, …). They freeze cached apps with the cgroup-v2 freezer, which also
//! swallows the `com.google.android.c2dm.intent.RECEIVE` broadcast we inject:
//! the broadcast is queued against a frozen process, the receiver never runs,
//! so no notification appears. We thaw the app's cgroups (write `0` to
//! `cgroup.freeze`) and the caller holds them thawed across injection plus a
//! short processing window; the freezer re-freezes the app afterwards.
//!
//! Best-effort throughout: anything unreadable or absent is skipped. Only the
//! data-message inject path needs this — notification-message FCM is shown by
//! the notifier without waking the app at all.

use std::{fs, path::PathBuf};

/// `cgroup.freeze` files for every running process of `pkg` (the main process
/// and any `pkg:suffix` child processes).
pub fn freeze_files(pkg: &str) -> Vec<PathBuf> {
    let mut out = Vec::new();
    if pkg.is_empty() {
        return out;
    }
    let Ok(entries) = fs::read_dir("/proc") else {
        return out;
    };
    let sub = format!("{pkg}:");
    for entry in entries.flatten() {
        let name = entry.file_name();
        let Some(pid) = name.to_str() else { continue };
        if pid.is_empty() || !pid.bytes().all(|b| b.is_ascii_digit()) {
            continue;
        }
        let Ok(cmdline) = fs::read(format!("/proc/{pid}/cmdline")) else {
            continue;
        };
        let bytes = cmdline.split(|b| *b == 0).next().unwrap_or(&[]);
        let proc = String::from_utf8_lossy(bytes);
        let proc: &str = &proc;
        if proc != pkg && !proc.starts_with(sub.as_str()) {
            continue;
        }
        let Ok(cgroup) = fs::read_to_string(format!("/proc/{pid}/cgroup")) else {
            continue;
        };
        // cgroup v2 reports a single "0::<path>" line.
        if let Some(path) = cgroup.lines().find_map(|l| l.strip_prefix("0::")) {
            let file = PathBuf::from(format!("/sys/fs/cgroup{}/cgroup.freeze", path.trim()));
            if file.exists() {
                out.push(file);
            }
        }
    }
    out
}

/// Write `0` (thawed) to each freeze file. Best-effort; errors are ignored
/// because a freezer module may re-freeze between our read and write.
pub fn thaw(files: &[PathBuf]) {
    for file in files {
        let _ = fs::write(file, b"0");
    }
}

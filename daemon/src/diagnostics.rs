use crate::clock::boot;
use serde::{Serialize, Serializer};
use std::{collections::BTreeMap, fs, path::Path, process::Command};

#[derive(Default, Serialize)]
pub struct Device {
    sdk: Option<u32>,
    release: Option<String>,
    manufacturer: Option<String>,
    brand: Option<String>,
    model: Option<String>,
    rom: Option<String>,
    kernel: Option<String>,
    selinux: Option<&'static str>,
}

impl Device {
    pub fn client(&self, root: &Root) -> serde_json::Value {
        serde_json::json!({
            "version": env!("CARGO_PKG_VERSION"),
            "brand": self.brand,
            "model": self.model,
            "android": self.release,
            "sdk": self.sdk,
            "root": root.kind,
        })
    }

    pub fn parse_properties(&mut self, props: &str) {
        for line in props.lines() {
            let Some((name, value)) = line
                .strip_prefix('[')
                .and_then(|s| s.strip_suffix(']'))
                .and_then(|s| s.split_once("]: ["))
            else {
                continue;
            };
            match name {
                "ro.build.version.sdk" => self.sdk = value.parse().ok(),
                "ro.build.version.release" => self.release = Some(value.into()),
                "ro.product.manufacturer" => self.manufacturer = Some(value.into()),
                "ro.product.brand" => self.brand = Some(value.into()),
                "ro.product.model" => self.model = Some(value.into()),
                "ro.build.display.id" => self.rom = Some(value.into()),
                _ => {}
            }
        }
    }

    pub fn read() -> Self {
        let mut device = Self::default();
        if let Ok(out) = Command::new("/system/bin/getprop").output() {
            device.parse_properties(&String::from_utf8_lossy(&out.stdout));
        }
        // This procfs entry exposes the uname release of the current UTS namespace.
        device.kernel = fs::read_to_string("/proc/sys/kernel/osrelease")
            .ok()
            .map(|s| s.trim_end().to_owned());
        device.selinux = match fs::read_to_string("/sys/fs/selinux/enforce")
            .as_deref()
            .map(str::trim)
        {
            Ok("1") => Some("enforcing"),
            Ok("0") => Some("permissive"),
            _ => None,
        };
        device
    }
}

#[derive(Serialize)]
pub struct Root {
    #[serde(rename = "type")]
    kind: &'static str,
    #[serde(skip_serializing_if = "Option::is_none")]
    version: Option<String>,
}

impl Root {
    pub fn detect(adb: &Path) -> Self {
        let magisk: &[&str] = &[
            "magisk/magisk",
            "magisk/magisk64",
            "/system/bin/magisk",
            "/sbin/magisk",
            "/debug_ramdisk/magisk",
        ];
        for (kind, folder, binaries, flag) in [
            (
                "kernelsu",
                "ksu",
                &["ksud", "ksu/bin/ksud"][..],
                "--version",
            ),
            ("apatch", "ap", &["apd", "ap/bin/apd"][..], "--version"),
            ("magisk", "magisk", magisk, "-v"),
        ] {
            let dir = adb.join(folder);
            if dir.is_dir() {
                let version = fs::read_to_string(dir.join("version"))
                    .ok()
                    .and_then(|s| version_line(&s))
                    .or_else(|| {
                        binaries
                            .iter()
                            .find_map(|bin| command_version(&adb.join(bin), flag))
                    });
                return Self { kind, version };
            }
        }
        Self {
            kind: "unknown",
            version: None,
        }
    }
}

fn command_version(path: &Path, flag: &str) -> Option<String> {
    if !path.is_file() {
        return None;
    }
    let out = Command::new("/system/bin/toybox")
        .args(["timeout", "-s", "KILL", "1"])
        .arg(path)
        .arg(flag)
        .output()
        .ok()?;
    if !out.status.success() {
        return None;
    }
    version_line(&String::from_utf8_lossy(&out.stdout))
}

fn version_line(text: &str) -> Option<String> {
    text.lines()
        .map(str::trim)
        .find(|line| !line.is_empty())
        .map(|line| line.chars().take(128).collect())
}

#[derive(Default, Serialize)]
pub struct Radio {
    total: u64,
    by_label: BTreeMap<u32, u64>,
    #[serde(rename = "last_active_ago_ms", serialize_with = "elapsed")]
    last_active_ms: Option<u64>,
    pub matched: u64,
}

fn elapsed<S: Serializer>(last: &Option<u64>, serializer: S) -> Result<S::Ok, S::Error> {
    last.map(|at| boot().saturating_sub(at))
        .serialize(serializer)
}

impl Radio {
    pub fn received(&mut self, label: Option<u32>, now: u64) {
        self.total += 1;
        self.last_active_ms = Some(now);
        if let Some(id) = label {
            if let Some(count) = self.by_label.get_mut(&id) {
                *count += 1;
            } else if self.by_label.len() < 8 {
                self.by_label.insert(id, 1);
            }
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn root_directory_priority_and_optional_version() {
        let adb = crate::tests::Temp::new();
        for (dir, expected) in [
            ("", "unknown"),
            ("magisk", "magisk"),
            ("ap", "apatch"),
            ("ksu", "kernelsu"),
        ] {
            if !dir.is_empty() {
                fs::create_dir(adb.0.join(dir)).unwrap();
            }
            let root = serde_json::to_value(Root::detect(&adb.0)).unwrap();
            assert_eq!(root["type"], expected);
            assert!(root.get("version").is_none());
        }
        fs::write(adb.0.join("ksu/version"), " 12345\n").unwrap();
        assert_eq!(Root::detect(&adb.0).version.as_deref(), Some("12345"));
    }

    #[test]
    fn radio_tracks_every_edge_and_bounds_the_label_map() {
        let mut radio = Radio::default();
        assert!(serde_json::to_value(&radio).unwrap()["last_active_ago_ms"].is_null());
        let now = boot();
        for id in 0..10 {
            radio.received(Some(id), now);
        }
        radio.received(Some(0), now);
        radio.received(None, now);
        let snapshot = serde_json::to_value(&radio).unwrap();
        assert_eq!(snapshot["total"], 12);
        assert_eq!(snapshot["by_label"].as_object().unwrap().len(), 8);
        assert_eq!(snapshot["by_label"]["0"], 2);
        assert!(snapshot["by_label"].get("8").is_none());
        assert!(snapshot["last_active_ago_ms"].as_u64().unwrap() <= boot() - now);
    }
}

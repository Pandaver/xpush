use crate::{
    clock::wall,
    diagnostics::{Device, Radio, Root},
    heartbeat::{restore_locks, upgrade, Limits, Networks, RULES},
    log::Log,
};
use serde::{Deserialize, Serialize};
use std::{
    cell::RefCell,
    collections::{BTreeMap, VecDeque},
    fs::{self, File, OpenOptions},
    io::{self, Write},
    os::unix::fs::OpenOptionsExt,
    path::{Path, PathBuf},
    rc::Rc,
};
use tokio_tungstenite::tungstenite::http::Uri;

fn deserialize_pin<'de, D: serde::Deserializer<'de>>(de: D) -> Result<Option<[u8; 32]>, D::Error> {
    use base64::{engine::general_purpose::STANDARD, Engine};
    use serde::de::Error;

    let invalid = || D::Error::custom("invalid server_pin");
    let value = String::deserialize(de).map_err(|_| invalid())?;
    if value.is_empty() {
        return Ok(None);
    }
    value
        .strip_prefix("sha256//")
        .and_then(|s| STANDARD.decode(s).ok())
        .and_then(|bytes| bytes.try_into().ok())
        .map(Some)
        .ok_or_else(invalid)
}

#[derive(Deserialize)]
#[serde(default)]
pub struct Config {
    pub server: String,
    #[serde(deserialize_with = "deserialize_pin")]
    pub server_pin: Option<[u8; 32]>,
    pub token: String,
    pub module_dir: PathBuf,
    pub allow_packages: Vec<String>,
    pub hb_initial: u64,
    pub hb_min: u64,
    pub hb_step: u64,
    pub hb_max_mobile: u64,
    pub hb_max_wifi: u64,
    pub log_level: String,
}
impl Default for Config {
    fn default() -> Self {
        Self {
            server: String::new(),
            server_pin: None,
            token: String::new(),
            module_dir: "/data/adb/modules/xpush".into(),
            allow_packages: vec![],
            hb_initial: 240,
            hb_min: 60,
            hb_step: 120,
            hb_max_mobile: 1680,
            hb_max_wifi: 3600,
            log_level: "info".into(),
        }
    }
}
impl Config {
    pub fn read(path: &Path) -> io::Result<Self> {
        let c: Self =
            toml::from_str(&fs::read_to_string(path)?).map_err(|e: toml::de::Error| {
                // TOML's full diagnostic can include the device token.
                io::Error::other(if e.message() == "invalid server_pin" {
                    "invalid server_pin"
                } else {
                    "invalid config.toml"
                })
            })?;
        let uri: Uri = c
            .server
            .parse()
            .map_err(|_| io::Error::other("invalid server URI"))?;
        if uri.scheme_str() != Some("wss")
            || uri.host().is_none()
            || uri.authority().unwrap().as_str().contains('@')
        {
            return Err(io::Error::other(
                "server must be a wss URL without embedded credentials",
            ));
        }
        if c.token.is_empty() || !c.token.bytes().all(|b| b.is_ascii_graphic()) {
            return Err(io::Error::other("invalid device token"));
        }
        if !matches!(c.log_level.as_str(), "debug" | "info" | "warn" | "error") {
            return Err(io::Error::other("invalid log_level"));
        }
        if c.hb_min == 0
            || c.hb_min > 600
            || c.hb_step == 0
            || c.hb_step > 86400
            || [c.hb_max_mobile, c.hb_max_wifi]
                .iter()
                .any(|v| !(c.hb_min..=86400).contains(v))
        {
            return Err(io::Error::other("invalid heartbeat bounds"));
        }
        Ok(c)
    }
    pub fn limits(&self) -> Limits {
        Limits {
            initial: self.hb_initial,
            min: self.hb_min,
            step: self.hb_step,
            mobile: self.hb_max_mobile,
            wifi: self.hb_max_wifi,
        }
    }
}
#[derive(Default, Deserialize, Serialize, Clone, PartialEq)]
#[serde(default)]
pub struct Saved {
    pub epoch: String,
    pub ack: u64,
    pub nets: Networks,
    pub boot_id: String,
    /// Revision of the heartbeat rules that wrote `nets`; see `heartbeat::RULES`.
    pub heartbeat_rules: u32,
    /// Block GMS's own FCM connection while the takeover is healthy; None means
    /// the default, on.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub gms_block: Option<bool>,
}
pub struct Store {
    pub saved: RefCell<Saved>,
    path: PathBuf,
}
impl Store {
    pub fn open(dir: &Path, now: u64) -> io::Result<Self> {
        let path = dir.join("state.json");
        let id = fs::read_to_string("/proc/sys/kernel/random/boot_id")?
            .trim()
            .to_owned();
        let saved: Saved = match fs::read(&path) {
            Ok(b) => serde_json::from_slice(&b).map_err(io::Error::other)?,
            Err(e) if e.kind() == io::ErrorKind::NotFound => Saved {
                boot_id: id.clone(),
                heartbeat_rules: RULES,
                ..Saved::default()
            },
            Err(e) => return Err(e),
        };
        let store = Self {
            saved: RefCell::new(saved),
            path,
        };
        store.update(|s| {
            upgrade(&mut s.nets, s.heartbeat_rules);
            s.heartbeat_rules = RULES;
            restore_locks(&mut s.nets, s.boot_id == id, now, wall());
            s.boot_id = id;
        })?;
        Ok(store)
    }
    pub fn update(&self, edit: impl FnOnce(&mut Saved)) -> io::Result<()> {
        let mut old = self.saved.borrow_mut();
        let mut next = old.clone();
        edit(&mut next);
        if next == *old {
            return Ok(());
        }
        let tmp = self.path.with_extension("json.tmp");
        let mut file = OpenOptions::new()
            .write(true)
            .create(true)
            .truncate(true)
            .mode(0o600)
            .open(&tmp)?;
        file.write_all(&serde_json::to_vec(&next)?)?;
        file.sync_all()?;
        fs::rename(tmp, &self.path)?;
        File::open(self.path.parent().unwrap())?.sync_all()?;
        *old = next;
        Ok(())
    }
}
#[derive(Serialize)]
pub struct NotifierStatus {
    pub pkg: String,
    pub user: u32,
    pub uid: u32,
    pub pid: u32,
    pub last_used_at: u64,
}
const RECENT_LIMIT: usize = 20;
#[derive(Serialize)]
pub struct Recent {
    pub seq: u64,
    /// "post", "cancel" or "fcm" (relayed FCM, which carries no title).
    pub op: String,
    pub at: u64,
    pub to: String,
    pub title: String,
    pub ok: bool,
    pub err: Option<String>,
    pub latency_ms: u64,
}
#[derive(Serialize)]
pub struct Status {
    pub running: bool,
    pub pid: u32,
    pub version: &'static str,
    pub started_at: u64,
    pub device: Device,
    pub root: Root,
    pub radio: Radio,
    pub connected: bool,
    pub connected_since: Option<u64>,
    pub auth_failed: bool,
    pub server: String,
    pub tls: &'static str,
    pub net_key: String,
    pub net_type: Option<&'static str>,
    pub iface: String,
    pub t_current: Option<u64>,
    #[serde(serialize_with = "status_networks")]
    pub nets: Networks,
    pub ping_piggyback: u64,
    pub ping_backstop: u64,
    /// Backstops sent while the radio was already on, so they woke nothing.
    pub ping_radio_on: u64,
    pub ping_probe: u64,
    pub pong_timeouts: u64,
    pub reconnects: u64,
    pub msgs_received: u64,
    pub recent: VecDeque<Recent>,
    pub msgs_failed: BTreeMap<String, u64>,
    /// Relayed FCM messages, counted apart from pushes.
    pub fcm_received: u64,
    pub fcm_failed: BTreeMap<String, u64>,
    pub last_msg_at: Option<u64>,
    pub notifier_restarts: u64,
    pub notifiers: Vec<NotifierStatus>,
    pub uevent_active: bool,
    pub alarm_clock: &'static str,
    pub last_error: Option<String>,
}
pub type Stats = Rc<RefCell<Status>>;
fn status_networks<S: serde::Serializer>(
    nets: &Networks,
    serializer: S,
) -> Result<S::Ok, S::Error> {
    use serde::ser::SerializeMap;
    let mut map = serializer.serialize_map(Some(nets.len()))?;
    for (key, n) in nets {
        map.serialize_entry(
            key,
            &serde_json::json!({"t":n.t,"successes":n.successes,
            "evidence":n.evidence,"locked_until":n.locked_until}),
        )?;
    }
    map.end()
}
impl Status {
    pub fn apply_config(&mut self, config: &Config) {
        self.server.clone_from(&config.server);
        self.tls = if config.server_pin.is_some() {
            "pinned"
        } else {
            "ca"
        };
    }

    pub fn record(
        &mut self,
        seq: u64,
        m: &serde_json::Value,
        err: Option<String>,
        at_ms: u64,
        latency_ms: u64,
    ) {
        if self.recent.len() == RECENT_LIMIT {
            self.recent.pop_back();
        }
        self.recent.push_front(Recent {
            seq,
            op: m["op"].as_str().unwrap_or("post").to_owned(),
            at: at_ms / 1000,
            to: m["to"].as_str().unwrap_or_default().to_owned(),
            title: m["title"]
                .as_str()
                .unwrap_or_default()
                .chars()
                .take(40)
                .collect(),
            ok: err.is_none(),
            err,
            latency_ms,
        });
    }
    pub fn new(server: String, alarm: &'static str, nets: Networks) -> Stats {
        Rc::new(RefCell::new(Self {
            running: true,
            pid: std::process::id(),
            version: env!("CARGO_PKG_VERSION"),
            started_at: wall(),
            device: Device::read(),
            root: Root::detect(Path::new("/data/adb")),
            radio: Radio::default(),
            connected: false,
            connected_since: None,
            auth_failed: false,
            server,
            tls: "ca",
            net_key: String::new(),
            net_type: None,
            iface: String::new(),
            t_current: None,
            nets,
            ping_piggyback: 0,
            ping_backstop: 0,
            ping_radio_on: 0,
            ping_probe: 0,
            pong_timeouts: 0,
            reconnects: 0,
            msgs_received: 0,
            recent: VecDeque::with_capacity(RECENT_LIMIT),
            msgs_failed: Default::default(),
            fcm_received: 0,
            fcm_failed: Default::default(),
            last_msg_at: None,
            notifier_restarts: 0,
            notifiers: vec![],
            uevent_active: false,
            alarm_clock: alarm,
            last_error: None,
        }))
    }
}
pub fn report(stats: &Stats, log: &Log, message: &str) {
    stats.borrow_mut().last_error = Some(message.into());
    log.write("warn", message);
}

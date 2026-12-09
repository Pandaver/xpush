use std::io;
use tokio::process::Command;

/// This device's GMS check-in credentials (decimal strings), read as root.
#[derive(Debug, Clone)]
pub struct Creds {
    pub android_id: String,
    pub security_token: String,
}

const CHECKIN_PREFS: &str = "/data/data/com.google.android.gms/shared_prefs/CheckinService.xml";

/// Reads the MCS credentials needed for the server to take over FCM. The
/// security token comes from the GMS check-in prefs; the android id from the
/// GcmService dump (its "DeviceID"). Everything stays in memory.
pub async fn read_creds() -> io::Result<Creds> {
    let xml = std::fs::read_to_string(CHECKIN_PREFS)?;
    let security_token = extract_pref_long(&xml, "CheckinTask_securityToken")
        .ok_or_else(|| io::Error::new(io::ErrorKind::NotFound, "security token not found"))?;
    let android_id = read_android_id().await?;
    Ok(Creds {
        android_id,
        security_token,
    })
}

/// Parses `<long name="KEY" value="123" />` from an Android shared-prefs XML.
fn extract_pref_long(xml: &str, name: &str) -> Option<String> {
    let needle = format!("name=\"{name}\"");
    let line = xml.lines().find(|l| l.contains(&needle))?;
    let value = line.split("value=\"").nth(1)?.split('"').next()?;
    if !value.is_empty() && value.bytes().all(|b| b.is_ascii_digit()) {
        Some(value.to_string())
    } else {
        None
    }
}

async fn read_android_id() -> io::Result<String> {
    let out = Command::new("dumpsys")
        .args([
            "activity",
            "service",
            "com.google.android.gms/.gcm.GcmService",
        ])
        .output()
        .await?;
    for line in String::from_utf8_lossy(&out.stdout).lines() {
        if let Some(rest) = line.trim().strip_prefix("DeviceID: ") {
            let id = rest.trim();
            if !id.is_empty() && id.bytes().all(|b| b.is_ascii_digit()) {
                return Ok(id.to_string());
            }
        }
    }
    Err(io::Error::new(
        io::ErrorKind::NotFound,
        "GCM DeviceID not found",
    ))
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn parses_security_token() {
        let xml = r#"<?xml version='1.0'?>
<map>
    <long name="CheckinTask_securityToken" value="9876543210" />
    <long name="CheckinService_lastCheckinSuccessTime" value="1700000000000" />
</map>"#;
        assert_eq!(
            extract_pref_long(xml, "CheckinTask_securityToken").as_deref(),
            Some("9876543210")
        );
    }

    #[test]
    fn rejects_missing_or_nonnumeric() {
        assert_eq!(extract_pref_long("<map></map>", "X"), None);
        let xml = r#"<string name="X" value="abc" />"#;
        assert_eq!(extract_pref_long(xml, "X"), None);
    }
}

use serde_json::{json, Value};
use std::cell::{Cell, RefCell};
use std::rc::Rc;
use tokio::sync::Notify;

/// A queued FCM control action to send on the live WS connection.
pub enum Pending {
    /// Upload credentials; `id` tags the frame so its reply can be matched.
    Enable {
        creds: Creds,
        mode: CredsMode,
        id: u64,
    },
    Disable {
        id: u64,
    },
}

/// How an upload relates to what the server holds. Refresh and Resume only
/// update a credential the server still has (the server refuses them after the
/// admin cleared it), so only Enable, which the page asks consent for, can
/// create one.
#[derive(Clone, Copy, PartialEq, Eq)]
pub enum CredsMode {
    Enable,
    Refresh,
    Resume,
}

/// Bridge couples the control socket (WebUI) to the server connection: the
/// control handler queues credential uploads / status requests, the connection
/// loop drains them, and inbound status replies land back here for the WebUI.
pub struct Bridge {
    pending: RefCell<Option<Pending>>,
    /// Id of the requested status query, 0 when none is waiting to be sent.
    want_status: Cell<u64>,
    next_id: Cell<u64>,
    /// A control command that changes the takeover is in flight.
    pub writing: Cell<bool>,
    status: RefCell<Value>,
    server_fcm: Cell<bool>,
    server_ids: Cell<bool>,
    /// The last few tagged replies, so a waiter still finds its answer when another
    /// status frame overwrote `status` before it ran.
    replies: RefCell<std::collections::VecDeque<(u64, Value)>>,
    /// Bumped on every status update, so a waiter can tell a fresh reply from the
    /// snapshot it started with.
    version: Cell<u64>,
    pub notify: Notify,
    /// Woken whenever a status arrives, so a control command can wait briefly
    /// for the server's reply instead of returning a stale snapshot.
    pub updated: Notify,
    /// The connected server relays GMS's own messages and reports relay health
    /// changes ("fcm_gms"): only then may GMS's own connection be blocked.
    server_gms: Cell<bool>,
    /// A server connection is up (between hello and disconnect).
    online: Cell<bool>,
    /// Bumped on every hello and disconnect.
    conn_gen: Cell<u64>,
    /// Boot-clock ms since when no status from the current connection has
    /// confirmed the relay; None once one has. Starts unconfirmed, and a
    /// disconnect starts it again.
    unconfirmed_since: Cell<Option<u64>>,
    /// Woken when the GMS block may need re-evaluating (connection or setting).
    pub gms_changed: Notify,
}

impl Bridge {
    pub fn new() -> Rc<Self> {
        Rc::new(Self {
            pending: RefCell::new(None),
            want_status: Cell::new(0),
            next_id: Cell::new(0),
            writing: Cell::new(false),
            status: RefCell::new(json!({"mcs":"unknown"})),
            server_fcm: Cell::new(false),
            server_ids: Cell::new(false),
            replies: RefCell::new(std::collections::VecDeque::with_capacity(8)),
            version: Cell::new(0),
            notify: Notify::new(),
            updated: Notify::new(),
            server_gms: Cell::new(false),
            online: Cell::new(false),
            conn_gen: Cell::new(0),
            unconfirmed_since: Cell::new(Some(crate::clock::boot())),
            gms_changed: Notify::new(),
        })
    }
    /// Records the server connection going down (boot-clock ms): the last
    /// status no longer describes a live relay.
    pub fn set_offline(&self, now: u64) {
        if self.unconfirmed_since.get().is_none() {
            self.unconfirmed_since.set(Some(now));
        }
        self.online.set(false);
        self.conn_gen.set(self.conn_gen.get() + 1);
        self.gms_changed.notify_one();
    }
    pub fn conn_gen(&self) -> u64 {
        self.conn_gen.get()
    }
    pub fn online(&self) -> bool {
        self.online.get()
    }
    pub fn unconfirmed_since(&self) -> Option<u64> {
        self.unconfirmed_since.get()
    }
    pub fn server_gms(&self) -> bool {
        self.server_gms.get()
    }
    /// Records whether the connected server advertised the fcm capability, and
    /// whether it echoes control frame ids ("fcm_id").
    pub fn set_server_fcm(&self, yes: bool, ids: bool, gms: bool) {
        self.server_fcm.set(yes);
        self.server_ids.set(ids);
        self.server_gms.set(gms);
        self.online.set(true);
        self.conn_gen.set(self.conn_gen.get() + 1);
        self.gms_changed.notify_one();
    }
    pub fn server_ids(&self) -> bool {
        self.server_ids.get()
    }
    /// The reply that echoed `id`, if it arrived recently.
    pub fn reply(&self, id: u64) -> Option<Value> {
        self.replies
            .borrow()
            .iter()
            .find(|(i, _)| *i == id)
            .map(|(_, v)| v.clone())
    }
    pub fn server_fcm(&self) -> bool {
        self.server_fcm.get()
    }
    pub fn request(&self, p: Pending) {
        *self.pending.borrow_mut() = Some(p);
        self.notify.notify_one();
    }
    pub fn request_status(&self, id: u64) {
        self.want_status.set(id);
        self.notify.notify_one();
    }
    /// A fresh id for a control frame; never 0, which means "untagged".
    pub fn next_id(&self) -> u64 {
        let id = self.next_id.get().wrapping_add(1).max(1);
        self.next_id.set(id);
        id
    }
    /// Takes the queued action and the id of a requested status query, if any.
    pub fn take(&self) -> (Option<Pending>, Option<u64>) {
        let status = self.want_status.replace(0);
        (
            self.pending.borrow_mut().take(),
            (status != 0).then_some(status),
        )
    }
    pub fn set_status(&self, v: Value) {
        // A status frame from the server on this connection (not a local
        // error placeholder) confirms the relay's state.
        if v.get("enabled").is_some() {
            self.unconfirmed_since.set(None);
        }
        if let Some(id) = v.get("id").and_then(Value::as_u64) {
            let mut replies = self.replies.borrow_mut();
            if replies.len() == 8 {
                replies.pop_front();
            }
            replies.push_back((id, v.clone()));
        }
        *self.status.borrow_mut() = v;
        self.version.set(self.version.get() + 1);
        self.updated.notify_waiters();
    }
    pub fn version(&self) -> u64 {
        self.version.get()
    }
    pub fn status(&self) -> Value {
        self.status.borrow().clone()
    }
}

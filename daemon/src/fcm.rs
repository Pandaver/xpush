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
    Enable(Creds),
    Disable,
}

/// Bridge couples the control socket (WebUI) to the server connection: the
/// control handler queues credential uploads / status requests, the connection
/// loop drains them, and inbound status replies land back here for the WebUI.
pub struct Bridge {
    pending: RefCell<Option<Pending>>,
    want_status: RefCell<bool>,
    status: RefCell<Value>,
    server_fcm: Cell<bool>,
    pub notify: Notify,
}

impl Bridge {
    pub fn new() -> Rc<Self> {
        Rc::new(Self {
            pending: RefCell::new(None),
            want_status: RefCell::new(false),
            status: RefCell::new(json!({"mcs":"unknown"})),
            server_fcm: Cell::new(false),
            notify: Notify::new(),
        })
    }
    /// Records whether the connected server advertised the fcm capability.
    pub fn set_server_fcm(&self, yes: bool) {
        self.server_fcm.set(yes);
    }
    pub fn server_fcm(&self) -> bool {
        self.server_fcm.get()
    }
    pub fn request(&self, p: Pending) {
        *self.pending.borrow_mut() = Some(p);
        self.notify.notify_one();
    }
    pub fn request_status(&self) {
        *self.want_status.borrow_mut() = true;
        self.notify.notify_one();
    }
    /// Takes the queued action and whether a status refresh was requested.
    pub fn take(&self) -> (Option<Pending>, bool) {
        (
            self.pending.borrow_mut().take(),
            std::mem::replace(&mut *self.want_status.borrow_mut(), false),
        )
    }
    pub fn set_status(&self, v: Value) {
        *self.status.borrow_mut() = v;
    }
    pub fn status(&self) -> Value {
        self.status.borrow().clone()
    }
}

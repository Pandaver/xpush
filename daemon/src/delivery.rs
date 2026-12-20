use crate::{
    clock::{short, Clock},
    freeze,
    icons::{normalize, Icons},
    log::Log,
    notifier::{deterministic, Post},
    wakelock::Locks,
};
use futures_util::{
    future::{LocalBoxFuture, Shared},
    FutureExt,
};
use serde_json::{json, Value};
use std::{cell::RefCell, io, path::PathBuf, rc::Rc, time::Duration};
use tokio::sync::{mpsc, oneshot};
use tokio::time::sleep;
pub type Outcome = Option<String>;
const GMS: &str = "com.google.android.gms";
pub enum Command {
    Icon(String, oneshot::Sender<Option<String>>),
    /// seq, outcome, whether it was a relayed FCM message, done.
    Ack(u64, Outcome, bool, oneshot::Sender<()>),
}
pub type Link = mpsc::Sender<Command>;
#[derive(Default)]
pub struct Progress {
    pub due: u64,
    attempts: u8,
    pub finished: Option<Outcome>,
    in_flight: Option<Shared<LocalBoxFuture<'static, Result<(), String>>>>,
}
pub struct Delivery {
    pub icons: Icons,
    pub allow: Vec<String>,
    pub post: Rc<dyn Post>,
    pub inject: Rc<dyn crate::injector::Inject>,
    pub clock: Clock,
    pub locks: Rc<Locks>,
    pub log: Log,
    pub link: RefCell<Option<Link>>,
}
impl Delivery {
    async fn icon(&self, value: &Value) -> Option<PathBuf> {
        let sha = normalize(value.as_str()?)?;
        if let Some(hit) = self.icons.get(&sha) {
            return Some(hit);
        }
        let link = self.link.borrow().clone()?;
        let _guard = self.locks.guard();
        let data = short(5, async {
            let (tx, rx) = oneshot::channel();
            link.send(Command::Icon(sha.clone(), tx))
                .await
                .map_err(io::Error::other)?;
            rx.await.map_err(io::Error::other)
        })
        .await
        .ok()??;
        match self.icons.put(&sha, &data) {
            Ok(Some(path)) => Some(path),
            Ok(None) => {
                self.log.write("warn", "icon digest or encoding invalid");
                None
            }
            Err(e) => {
                self.log.write("warn", &format!("icon cache: {e}"));
                None
            }
        }
    }
    pub async fn run(&self, seq: u64, m: &Value, progress: Rc<RefCell<Progress>>) -> Outcome {
        let due = progress.borrow().due;
        if due > self.clock.now() {
            self.clock.until(due).await;
        }
        let guard = self.locks.guard();
        let Some(to) = m["to"].as_str().filter(|s| !s.is_empty()) else {
            return Some("bad_request".into());
        };
        let op = m.get("op").and_then(Value::as_str).unwrap_or("post");
        if !matches!(op, "post" | "cancel" | "fcm") {
            return Some("bad_request".into());
        }
        // Relayed FCM is not subject to the local allow_packages filter (the
        // server already applied the device's FCM allow list). A notification
        // message (carries a displayable title/body) is shown by the per-app
        // notifier, which works even while the target app is frozen. A data
        // message must be processed by the app itself, so it is injected as a
        // c2dm broadcast after thawing the app.
        if op == "fcm" {
            drop(guard);
            // GMS's own messages always go to GMS, never shown in its name.
            if to != GMS {
                if let Some(notify) = fcm_notification(m) {
                    return self.deliver_notify(seq, notify).await;
                }
            }
            return self.deliver_inject(seq, m).await;
        }
        if !self.allow.is_empty() && !self.allow.iter().any(|p| p == to) {
            return Some("not_allowed".into());
        }
        let mut request = json!({"op":op,"seq":seq,"m":m});
        if op == "post" {
            let large = self.icon(&m["icon_sha"]).await;
            let small = if m["icon_sha"] == m["small_icon_sha"] {
                large.clone()
            } else {
                self.icon(&m["small_icon_sha"]).await
            };
            if let Some(p) = large {
                request["icon_path"] = json!(p);
            }
            if let Some(p) = small {
                request["small_icon_path"] = json!(p);
            }
        }
        drop(guard);
        loop {
            let due = progress.borrow().due;
            if due > self.clock.now() {
                self.clock.until(due).await;
            }
            // Replay can resume an already dispatched notifier call after WS loss.
            let call = progress
                .borrow_mut()
                .in_flight
                .get_or_insert_with(|| {
                    let post = self.post.clone();
                    let request = request.clone();
                    async move { post.post(request).await }
                        .boxed_local()
                        .shared()
                })
                .clone();
            let r = call.await;
            let mut p = progress.borrow_mut();
            p.in_flight = None;
            p.attempts += 1;
            let outcome = match r {
                Ok(()) => None,
                Err(ref e) if deterministic(e) => Some(e.clone()),
                Err(_) if p.attempts >= 7 => Some("gave_up".into()),
                Err(_) => {
                    p.due = if p.attempts == 1 {
                        0
                    } else {
                        self.clock.now() + 60_000
                    };
                    continue;
                }
            };
            return outcome;
        }
    }

    // A data-message FCM: inject it as a c2dm broadcast so the app processes
    // it. The app is usually frozen by a background freezer, which would queue
    // and swallow the broadcast, so thaw it first and hold it thawed across the
    // injection plus a short processing window; the freezer re-freezes after.
    async fn deliver_inject(&self, seq: u64, m: &Value) -> Outcome {
        // Stay awake through the thaw window too. Its sleeps run on a clock that stops in
        // suspend, so without this the phone could sleep mid-window: the app is re-frozen and
        // this delivery, and every one queued behind it, waits for the next wake.
        let _guard = self.locks.guard();
        let request = json!({"op":"fcm","seq":seq,"m":m});
        let files = freeze::freeze_files(m["to"].as_str().unwrap_or(""));
        let hold = (!files.is_empty()).then(move || {
            tokio::task::spawn_local(async move {
                // Self-bounded (~24 s: two 10 s injection attempts and the 3 s
                // window) so a cancelled delivery can never leak a forever-thawing
                // loop; the caller aborts it earlier.
                for _ in 0..160 {
                    freeze::thaw(&files);
                    sleep(Duration::from_millis(150)).await;
                }
            })
        });
        let outcome = match self.inject.inject(request.clone()).await {
            Ok(()) => None,
            // "temporary" is a crashed or empty spawn; one short retry bounds
            // the duplicate risk from a lost reply while covering a transient
            // failure. FCM gets no long backoff: a stale code/sync is useless.
            Err(e) if e == "temporary" => match self.inject.inject(request).await {
                Ok(()) => None,
                Err(_) => Some("gave_up".into()),
            },
            // Deterministic (no_receiver/no_package/bad_request/inject_failed):
            // ack so it never blocks later notifications.
            Err(e) => Some(e),
        };
        if let Some(hold) = hold {
            // Keep the app thawed a little longer so its receiver finishes and
            // posts the notification before the freezer re-freezes it.
            if outcome.is_none() {
                sleep(Duration::from_millis(3000)).await;
            }
            hold.abort();
        }
        outcome
    }

    // A notification-message FCM: show it with the per-app notifier (as the
    // target app), which needs no running app process and so is immune to
    // freezing. No uploaded icon exists, so the notifier uses the app's own.
    async fn deliver_notify(&self, seq: u64, m: Value) -> Outcome {
        let request = json!({"op":"post","seq":seq,"m":m});
        match self.post.post(request.clone()).await {
            Ok(()) => None,
            Err(ref e) if deterministic(e) => Some(e.clone()),
            Err(_) => match self.post.post(request).await {
                Ok(()) => None,
                Err(e) => Some(e),
            },
        }
    }
}

// If a relayed FCM message carries a displayable notification payload
// (`gcm.notification.title`/`body`), build a notifier post for it; otherwise
// None, meaning it is a data message that must be injected into the app.
fn fcm_notification(m: &Value) -> Option<Value> {
    let data = m.get("data")?.as_object()?;
    let get = |k: &str| data.get(k).and_then(Value::as_str).filter(|s| !s.is_empty());
    let (title, body) = (get("gcm.notification.title"), get("gcm.notification.body"));
    if title.is_none() && body.is_none() {
        return None;
    }
    let to = m.get("to")?.as_str()?;
    let mut out = json!({
        "op": "post",
        "to": to,
        "user_id": m.get("user_id").and_then(Value::as_i64).unwrap_or(0),
    });
    if let Some(v) = title {
        out["title"] = json!(v);
    }
    if let Some(v) = body {
        out["body"] = json!(v);
    }
    // Only a real deep link is usable; click_action is an intent action the
    // notifier can't honour, so leave it out (tap then opens the app home).
    if let Some(v) = get("gcm.notification.link") {
        out["link"] = json!(v);
    }
    if let Some(v) = get("gcm.notification.android_channel_id") {
        out["channel"] = json!(v);
    }
    if let Some(v) = m.get("collapse_id").and_then(Value::as_str).filter(|s| !s.is_empty()) {
        out["collapse_id"] = json!(v);
    }
    Some(out)
}

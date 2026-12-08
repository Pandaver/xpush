use crate::{
    clock::{short, Clock},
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
use std::{cell::RefCell, io, path::PathBuf, rc::Rc};
use tokio::sync::{mpsc, oneshot};
pub type Outcome = Option<String>;
pub enum Command {
    Icon(String, oneshot::Sender<Option<String>>),
    Ack(u64, Outcome, oneshot::Sender<()>),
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
        // Relayed FCM goes to the root injector, not the per-app notifier, and
        // is not subject to the local allow_packages filter (the server already
        // applied the device's FCM allow list).
        if op == "fcm" {
            drop(guard);
            return self.deliver_fcm(seq, m).await;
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

    async fn deliver_fcm(&self, seq: u64, m: &Value) -> Outcome {
        let request = json!({"op":"fcm","seq":seq,"m":m});
        match self.inject.inject(request.clone()).await {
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
        }
    }
}

use serde::{Deserialize, Serialize};
use std::collections::BTreeMap;
#[cfg(test)]
mod tests;

/// Probing pause after T was lowered, or after a probe failed once. A single failure can be a
/// router reboot or a WAN redial rather than the idle timeout, so the pause is short.
const SHORT_LOCK_SECS: u64 = 86_400;
/// Probing pause after the probe failed again: the target really is past the idle timeout, and
/// trying it daily would leave pushes stuck on a dead connection every day.
const LONG_LOCK_SECS: u64 = 7 * 86_400;
/// A ping that went out this much later than its interval came from a late alarm. Its failure
/// shows only that the late silence was too long, not the interval.
const LATE_MS: u64 = 60_000;
/// Revision of the rules that produced saved network state. 0.16.2 (revision 0) lowered T and
/// locked probing for a week after any single quick reconnect, so a router that drops every
/// connection once a night drove T down without a way back; its locks are discarded on upgrade.
pub const RULES: u32 = 1;

// Deadlines use boot milliseconds. The wall-clock field is only a reboot bridge.
#[derive(Clone, Debug, Default, Serialize, Deserialize, PartialEq)]
#[serde(default)]
pub struct Network {
    pub t: u64,
    pub successes: u8,
    /// Quick reconnects after failed normal pings in a row, each on the connection that the
    /// previous one opened.
    pub evidence: u8,
    /// Failed probes since the last successful one.
    pub probe_fails: u8,
    pub locked_until: u64,
    pub lock_boot_ms: u64,
}
pub type Networks = BTreeMap<String, Network>;

#[derive(Clone, Copy, Debug)]
pub struct Limits {
    pub initial: u64,
    pub min: u64,
    pub step: u64,
    pub mobile: u64,
    pub wifi: u64,
}
impl Default for Limits {
    fn default() -> Self {
        Self {
            initial: 240,
            min: 60,
            step: 120,
            mobile: 1680,
            // A Wi-Fi ping costs next to nothing, while a home router seen in the field drops
            // connections after 34 to 42 minutes of silence, but not every time: a longer T
            // passes its probes there and still leaves some pushes stuck.
            wifi: 1800,
        }
    }
}
impl Limits {
    fn step_at(&self, t: u64) -> u64 {
        self.step.max(t.div_ceil(4))
    }

    fn raised(&self, key: &str, t: u64) -> u64 {
        (t + self.step_at(t)).min(self.max(key))
    }

    fn max(&self, key: &str) -> u64 {
        match key {
            "mobile" => self.mobile,
            k if k == "wifi" || k.starts_with("wifi:") => self.wifi,
            _ => 600,
        }
    }
}

/// Brings state saved under older rules in line with these.
pub fn upgrade(nets: &mut Networks, rules: u32) {
    if rules >= RULES {
        return;
    }
    for n in nets.values_mut() {
        n.locked_until = 0;
        n.lock_boot_ms = 0;
        n.evidence = 0;
        n.probe_fails = 0;
    }
}

pub fn restore_locks(nets: &mut Networks, same_boot: bool, now: u64, wall: u64) {
    for n in nets.values_mut() {
        if !same_boot {
            // Write the bounded deadline back so a clock far behind cannot extend it again.
            let left = n.locked_until.saturating_sub(wall).min(LONG_LOCK_SECS);
            n.lock_boot_ms = now + left * 1000;
            n.locked_until = wall + left;
        }
        if n.lock_boot_ms <= now {
            n.lock_boot_ms = 0;
            n.locked_until = 0;
        }
    }
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Ping {
    Backstop,
    Probe,
    Piggyback,
}

/// The ping in flight.
#[derive(Clone, Copy)]
struct Sent {
    kind: Ping,
    /// Seconds of silence before it went out.
    idle: u64,
    /// It went out more than LATE_MS after its interval.
    late: bool,
    /// The connection moved to another network key while it was in flight: its outcome still
    /// decides whether the connection lives, but teaches neither key anything.
    rekeyed: bool,
}

/// A lost ping on its way to the reconnect that shows whether the network itself was fine.
struct Candidate {
    key: String,
    at: u64,
    sent: Sent,
}

pub struct Heartbeat {
    pub nets: Networks,
    pub key: String,
    pub pending: Option<(Ping, u64)>,
    sent: Option<Sent>,
    last_io: u64,
    last_radio_sec: Option<u64>,
    candidate: Option<Candidate>,
    /// Silence, in seconds, that the ping behind the current key's one piece of evidence failed
    /// at. The next ping waits at least this long, so its outcome says whether that silence
    /// really is too long: an early piggyback would pass and wipe the evidence every time.
    evidence_idle: u64,
    limits: Limits,
}
impl Heartbeat {
    pub fn new(mut nets: Networks, limits: Limits) -> Self {
        // A restart ends the connection a pending failure would have to repeat on.
        for n in nets.values_mut() {
            n.evidence = 0;
        }
        Self {
            nets,
            limits,
            key: String::new(),
            pending: None,
            sent: None,
            last_io: 0,
            last_radio_sec: None,
            candidate: None,
            evidence_idle: 0,
        }
    }
    pub fn connected(&mut self, key: &str, now: u64, wall: u64) {
        self.key = key.to_owned();
        self.last_io = now;
        self.last_radio_sec = None;
        self.pending = None;
        self.sent = None;
        let max = self.limits.max(key);
        let n = self
            .nets
            .entry(self.key.clone())
            .or_insert_with(|| Network {
                t: self.limits.initial,
                ..Network::default()
            });
        n.t = n.t.clamp(self.limits.min, max);
        let Some(Candidate { key: old, at, sent }) = self.candidate.take() else {
            return;
        };
        // A quick reconnect on the same network means the connection was gone by the time the
        // ping went out, while the network itself works. That is the idle timeout, or a one-off
        // such as a router reboot or a WAN redial; only a repeat on the connection the reconnect
        // opened tells them apart.
        if old != key || now.saturating_sub(at) > 15_000 {
            if let Some(previous) = self.nets.get_mut(&old) {
                previous.evidence = 0;
            }
        } else if sent.late {
            // The long silence failed, which says nothing about the interval.
            n.evidence = 0;
        } else if sent.kind == Ping::Probe {
            // T is still the longest interval known to work.
            n.probe_fails = n.probe_fails.saturating_add(1);
            let secs = if n.probe_fails >= 2 {
                LONG_LOCK_SECS
            } else {
                SHORT_LOCK_SECS
            };
            Self::lock(n, now, wall, secs);
        } else {
            n.evidence = n.evidence.saturating_add(1);
            if n.evidence == 1 {
                self.evidence_idle = sent.idle;
            } else {
                n.evidence = 0;
                // Go below the silence that failed in one step rather than creeping down, so
                // the idle timeout costs one more stuck window, not several.
                let base = n.t.min(sent.idle);
                let t = (base - base.div_ceil(4)).max(self.limits.min);
                // At the floor there is nothing to protect; a lock would only keep a network
                // hit by flukes from ever probing again.
                if t < n.t {
                    n.t = t;
                    Self::lock(n, now, wall, SHORT_LOCK_SECS);
                }
            }
        }
    }
    /// The open connection now counts as another network, e.g. once the Wi-Fi gateway's MAC is
    /// known. Nothing was sent, so its idle time carries over: the NAT still sees one connection.
    /// A ping in flight keeps its deadline.
    pub fn rekey(&mut self, key: &str, now: u64, wall: u64) {
        let (last_io, pending, sent) = (self.last_io, self.pending, self.sent);
        if let Some(n) = self.nets.get_mut(&self.key) {
            n.evidence = 0;
        }
        self.connected(key, now, wall);
        self.last_io = last_io;
        self.pending = pending;
        self.sent = sent.map(|s| Sent { rekeyed: true, ..s });
    }
    pub fn connect_failed(&mut self) {
        if let Some(c) = self.candidate.take() {
            self.nets.get_mut(&c.key).unwrap().evidence = 0;
        }
    }
    pub fn traffic(&mut self, now: u64) {
        self.last_io = now;
    }
    fn probe_target(&self, now: u64) -> Option<u64> {
        let n = &self.nets[&self.key];
        (n.successes >= 3 && now >= n.lock_boot_ms && n.t < self.limits.max(&self.key))
            .then(|| self.limits.raised(&self.key, n.t))
    }
    pub fn deadline(&self, now: u64) -> Option<u64> {
        if self.pending.is_some() {
            return None;
        }
        let t = self.nets[&self.key].t;
        // Evaluate eligibility at the ordinary backstop to avoid a wake just to expire the lock.
        let interval = self
            .probe_target(now.max(self.last_io + t * 1000))
            .unwrap_or(t);
        Some(self.last_io + interval * 1000)
    }
    fn start(&mut self, kind: Ping, now: u64) -> Option<Ping> {
        let idle = now.saturating_sub(self.last_io);
        let interval = match kind {
            Ping::Probe => self.probe_target(now),
            _ => None,
        }
        .unwrap_or(self.nets[&self.key].t);
        self.sent = Some(Sent {
            kind,
            idle: idle / 1000,
            late: idle > interval * 1000 + LATE_MS,
            rekeyed: false,
        });
        self.last_io = now;
        self.pending = Some((kind, now));
        Some(kind)
    }
    pub fn alarm(&mut self, now: u64) -> Option<Ping> {
        if now < self.deadline(now)? {
            return None;
        }
        self.start(
            if self.probe_target(now).is_some() {
                Ping::Probe
            } else {
                Ping::Backstop
            },
            now,
        )
    }
    pub fn radio(&mut self, now: u64) -> Option<Ping> {
        if self.pending.is_some() {
            return None;
        }
        let idle = now.saturating_sub(self.last_io);
        if let Some(target) = self.probe_target(now) {
            // An early radio edge must not consume the first eligible edge in the same second.
            return if idle >= target * 1000 {
                self.start(Ping::Probe, now)
            } else {
                None
            };
        }
        let second = now / 1000;
        if self.last_radio_sec.replace(second) == Some(second) {
            return None;
        }
        let n = &self.nets[&self.key];
        let mut threshold = (n.t * 750).max(60_000);
        if n.evidence > 0 {
            threshold = threshold.max(self.evidence_idle.min(n.t) * 1000);
        }
        if idle < threshold {
            return None;
        }
        self.start(Ping::Piggyback, now)
    }
    pub fn pong(&mut self, now: u64) -> bool {
        let Some((kind, sent)) = self.pending else {
            return false;
        };
        if now.saturating_sub(sent) > 10_000 {
            return false;
        }
        self.pending = None;
        self.last_io = now;
        if self.sent.take().is_some_and(|s| s.rekeyed) {
            return true;
        }
        let n = self.nets.get_mut(&self.key).unwrap();
        match kind {
            Ping::Probe => {
                n.t = self.limits.raised(&self.key, n.t);
                n.successes = 0;
                n.evidence = 0;
                n.probe_fails = 0;
            }
            Ping::Backstop | Ping::Piggyback => {
                // Both normal send paths require at least three quarters of T idle.
                n.successes = n.successes.saturating_add(1).min(3);
                n.evidence = 0;
            }
        }
        true
    }
    /// Never shortens a longer lock already in place. Only the boot-time deadline is compared;
    /// the Unix one is derived from it, so a wall clock that moved cannot revive an old lock.
    fn lock(n: &mut Network, now: u64, wall: u64, secs: u64) {
        let until = n.lock_boot_ms.max(now + secs * 1000);
        n.lock_boot_ms = until;
        n.locked_until = wall + (until - now).div_ceil(1000);
        n.successes = 0;
    }
    pub fn lost(&mut self, now: u64, eligible_for_evidence: bool) {
        self.pending = None;
        let sent = self.sent.take();
        let Some(n) = self.nets.get_mut(&self.key) else {
            return;
        };
        match sent {
            // Leaving the network or failing to get back says nothing about its idle timeout.
            Some(sent) if eligible_for_evidence && !sent.rekeyed => {
                n.successes = 0;
                self.candidate = Some(Candidate {
                    key: self.key.clone(),
                    at: now,
                    sent,
                });
            }
            Some(_) => {
                n.successes = 0;
                n.evidence = 0;
            }
            // The connection ended some other way, so the next failure no longer follows on
            // from the last: a reboot and a redial on the same night stay two one-offs.
            None => n.evidence = 0,
        }
    }
}

#[derive(Default)]
pub struct Backoff {
    pub failures: usize,
    pub auth_failed: bool,
    last: Option<u64>,
    pub due: u64,
}
impl Backoff {
    pub fn start(&mut self, now: u64) {
        self.last = Some(now);
    }
    pub fn failed(&mut self, now: u64) {
        let delay = [5, 15, 60, 300, 900][self.failures.min(4)];
        self.failures = self.failures.saturating_add(1);
        self.due = now + delay * 1000;
    }
    pub fn expedite(&mut self, now: u64, network_change: bool) {
        if self.auth_failed {
            return;
        }
        if network_change {
            self.failures = 0;
        }
        if self.failures < 3 {
            self.due = now.max(self.last.map_or(0, |last| last + 5000));
        }
    }
}

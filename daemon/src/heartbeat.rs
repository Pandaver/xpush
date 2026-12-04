use serde::{Deserialize, Serialize};
use std::collections::BTreeMap;
#[cfg(test)]
mod tests;

// Deadlines use boot milliseconds. The wall-clock field is only a reboot bridge.
#[derive(Clone, Debug, Default, Serialize, Deserialize, PartialEq)]
#[serde(default)]
pub struct Network {
    pub t: u64,
    pub successes: u8,
    pub evidence: u8,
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
            wifi: 3600,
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

pub fn restore_locks(nets: &mut Networks, same_boot: bool, now: u64, wall: u64) {
    for n in nets.values_mut() {
        if !same_boot {
            n.lock_boot_ms = now + n.locked_until.saturating_sub(wall).min(86400) * 1000;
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

pub struct Heartbeat {
    pub nets: Networks,
    pub key: String,
    pub pending: Option<(Ping, u64)>,
    last_io: u64,
    last_radio_sec: Option<u64>,
    evidence_candidate: Option<(String, u64)>,
    limits: Limits,
}
impl Heartbeat {
    pub fn new(nets: Networks, limits: Limits) -> Self {
        Self {
            nets,
            limits,
            key: String::new(),
            pending: None,
            last_io: 0,
            last_radio_sec: None,
            evidence_candidate: None,
        }
    }
    pub fn connected(&mut self, key: &str, now: u64, wall: u64) {
        self.key = key.to_owned();
        self.last_io = now;
        self.last_radio_sec = None;
        self.pending = None;
        let max = self.limits.max(key);
        let n = self
            .nets
            .entry(self.key.clone())
            .or_insert_with(|| Network {
                t: self.limits.initial,
                ..Network::default()
            });
        n.t = n.t.clamp(self.limits.min, max);
        if let Some((old, since)) = self.evidence_candidate.take() {
            if old == key && now.saturating_sub(since) <= 15_000 {
                n.evidence = n.evidence.saturating_add(1);
                if n.evidence >= 2 {
                    n.t =
                        n.t.saturating_sub(self.limits.step_at(n.t))
                            .max(self.limits.min);
                    n.evidence = 0;
                    Self::lock(n, now, wall);
                }
            } else if let Some(previous) = self.nets.get_mut(&old) {
                previous.evidence = 0;
            }
        }
    }
    pub fn connect_failed(&mut self) {
        if let Some((key, _)) = self.evidence_candidate.take() {
            self.nets.get_mut(&key).unwrap().evidence = 0;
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
        let threshold = (self.nets[&self.key].t * 750).max(60_000);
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
        let n = self.nets.get_mut(&self.key).unwrap();
        match kind {
            Ping::Probe => {
                n.t = self.limits.raised(&self.key, n.t);
                n.successes = 0;
                n.evidence = 0;
            }
            Ping::Backstop | Ping::Piggyback => {
                // Both normal send paths require at least three quarters of T idle.
                n.successes = n.successes.saturating_add(1).min(3);
                n.evidence = 0;
            }
        }
        true
    }
    fn lock(n: &mut Network, now: u64, wall: u64) {
        n.lock_boot_ms = now + 86_400_000;
        n.locked_until = wall + 86_400;
        n.successes = 0;
    }
    pub fn lost(&mut self, now: u64, wall: u64, eligible_for_evidence: bool) {
        if let Some((kind, _)) = self.pending.take() {
            let n = self.nets.get_mut(&self.key).unwrap();
            match kind {
                Ping::Probe => Self::lock(n, now, wall),
                Ping::Backstop | Ping::Piggyback => {
                    n.successes = 0;
                    if eligible_for_evidence {
                        self.evidence_candidate = Some((self.key.clone(), now));
                    } else {
                        n.evidence = 0;
                    }
                }
            }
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

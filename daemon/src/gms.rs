//! Blocks GMS's own MCS connection while the server takes over FCM.
//!
//! With the takeover on, the server is logged in to MCS with this device's
//! credentials. GMS keeps trying to log in as well; each of its logins drops the
//! server's connection, and in China GMS connects and disconnects all day,
//! waking the radio for nothing. So while the relay is confirmed healthy we
//! reject GMS's connections to mtalk with iptables (owner match on the primary
//! user's GMS uid, whose check-in the server uses): ports 5228-5230 everywhere
//! and 443 to the mtalk hosts, its fallback, as resolved on any network since
//! start. A local REJECT never reaches the radio. The chain is updated in
//! place and never emptied while a block is in force: GMS retries the moment
//! the network changes, which is exactly when the rules are refreshed. GMS's
//! own messages (Find My Device, sign-in prompts) then arrive through the relay
//! and are injected into GMS.
//!
//! When in doubt, GMS gets its connection back. A block is only put in place
//! after a status frame on the current server connection, from a server that
//! advertises "fcm_gms", says the relay is healthy. Without such a confirmation
//! (offline, or a new connection not yet answered) an existing block is kept
//! for `UNCONFIRMED_GRACE_MS` at most, also when the connection drops while the
//! block's rules are being refreshed. The setting, a paused takeover and a
//! server-side outage of `DOWN_GRACE_MS` lift it at once. Rules are removed on
//! start, on exit, by the supervisor after the daemon dies, and on uninstall.
//! A block only counts as lifted once OUTPUT no longer jumps to the chain.
//! No periodic timer: decisions run on status frames, connection and network
//! changes, and one deadline while unconfirmed.

use crate::{clock::Clock, fcm::Bridge, log::Log, netmon::Event, state::Store, wakelock::Locks};
use futures_util::future::join_all;
use serde_json::{json, Value};
use std::{
    cell::{Cell, RefCell},
    io,
    net::IpAddr,
    os::unix::fs::MetadataExt,
    process::Stdio,
    rc::Rc,
    time::Duration,
};
use tokio::{process::Command, sync::broadcast};

pub const CHAIN: &str = "XPUSH_GMS";
/// The primary user's GMS: it holds the device's MCS connection, and its
/// check-in is the one uploaded to the server.
const GMS_DATA: &str = "/data/data/com.google.android.gms";
/// mtalk front ends GMS may reach on 443 when 5228 fails.
const HOSTS: &[&str] = &[
    "mtalk.google.com",
    "mtalk4.google.com",
    "alt-mtalk.google.com",
    "alt1-mtalk.google.com",
    "alt2-mtalk.google.com",
    "alt3-mtalk.google.com",
    "alt4-mtalk.google.com",
    "alt5-mtalk.google.com",
    "alt6-mtalk.google.com",
    "alt7-mtalk.google.com",
    "alt8-mtalk.google.com",
];
/// Keep a confirmed block this long without a fresh confirmation (offline from
/// the server, or reconnected and not yet answered).
pub const UNCONFIRMED_GRACE_MS: u64 = 10 * 60 * 1000;
/// Lift it when the server's own MCS connection has been down this long (the
/// server sends a status frame with the phone's next heartbeat).
pub const DOWN_GRACE_MS: u64 = 5 * 60 * 1000;
/// Re-resolve the mtalk hosts at most this often.
const RESOLVE_MS: u64 = 5 * 60 * 1000;
/// mtalk addresses kept per run: each network resolves to its own, and GMS may
/// still hold the previous network's.
const MAX_ADDRS: usize = 64;
/// Seconds an iptables call may wait for the xtables lock.
const LOCK_WAIT: &str = "5";

/// Shared block state, read by the control socket for the module page.
#[derive(Default)]
pub struct State {
    /// The block is in force.
    pub applied: Cell<bool>,
    /// Rules may be in the kernel: applied, or an apply/clear that failed.
    pub dirty: Cell<bool>,
    /// Why the block is not in force ("" when it is).
    pub reason: RefCell<&'static str>,
    /// Setting changes requested / evaluated, so a control command waits for
    /// the evaluation that includes its change.
    pub want_gen: Cell<u64>,
    pub done_gen: Cell<u64>,
    pub done: tokio::sync::Notify,
}

/// What the decision looks at.
pub struct Inputs<'a> {
    pub setting: bool,
    /// The connected server advertised "fcm_gms".
    pub server_gms: bool,
    pub online: bool,
    /// How long no status has confirmed the relay; None when one has, on the
    /// current connection.
    pub unconfirmed_for: Option<u64>,
    /// The block is in force now.
    pub applied: bool,
    pub status: &'a Value,
}

/// Whether the block should be on, or why not.
pub fn decide(i: &Inputs) -> Result<(), &'static str> {
    if !i.setting {
        return Err("off");
    }
    if i.online && !i.server_gms {
        return Err("server_unsupported");
    }
    healthy(i.status)?;
    match i.unconfirmed_for {
        None => Ok(()),
        // Without a fresh confirmation, only keep a block already in force.
        Some(_) if !i.applied => Err(if i.online { "waiting" } else { "offline" }),
        Some(ms) if ms >= UNCONFIRMED_GRACE_MS => Err("offline"),
        Some(_) => Ok(()),
    }
}

fn healthy(status: &Value) -> Result<(), &'static str> {
    if status["enabled"] != true {
        return Err("takeover_off");
    }
    // The outage length must be reported; reconnecting is fine while short.
    let Some(down_ms) = status["mcs_down_ms"].as_u64() else {
        return Err("relay_down");
    };
    match status["mcs"].as_str() {
        Some("connected") => Ok(()),
        Some("connecting" | "error") if down_ms < DOWN_GRACE_MS => Ok(()),
        _ => Err("relay_down"),
    }
}

fn evaluate(
    state: &State,
    bridge: &Bridge,
    store: &Store,
    clock: &Clock,
) -> Result<(), &'static str> {
    let status = bridge.status();
    let unconfirmed_for = bridge
        .unconfirmed_since()
        .map(|t| clock.now().saturating_sub(t));
    decide(&Inputs {
        setting: store.saved.borrow().gms_block.unwrap_or(true),
        server_gms: bridge.server_gms(),
        online: bridge.online(),
        unconfirmed_for,
        applied: state.applied.get(),
        status: &status,
    })
}

pub async fn run(
    state: Rc<State>,
    bridge: Rc<Bridge>,
    store: Rc<Store>,
    clock: Clock,
    locks: Rc<Locks>,
    mut events: broadcast::Receiver<Event>,
    log: Log,
) -> io::Result<()> {
    let mut ips: Vec<IpAddr> = Vec::new();
    // When the mtalk hosts were last looked up (attempted, whatever the result).
    let mut resolved_at: Option<u64> = None;
    // A network change since: rebuild the rules, and look the hosts up again
    // once RESOLVE_MS has passed.
    let mut net_pending = false;
    let mut dns_pending = false;
    let mut events_open = true;
    // The unconfirmed period whose deadline already fired, so a failure to
    // clear does not spin on a deadline in the past.
    let mut fired_for: Option<u64> = None;
    loop {
        let updated = bridge.updated.notified();
        tokio::pin!(updated);
        updated.as_mut().enable();
        let gen = state.want_gen.get();
        let mut want = evaluate(&state, &bridge, &store, &clock);
        // Rules are only (re)built on a fresh confirmation from the current
        // connection; a block kept through a grace period is left as it is.
        let confirmed = bridge.unconfirmed_since().is_none();
        let now = clock.now();
        let resolve_due = (ips.is_empty() || dns_pending)
            && resolved_at.is_none_or(|t| now.saturating_sub(t) >= RESOLVE_MS);
        if want.is_ok()
            && confirmed
            && (!state.applied.get() || net_pending || (dns_pending && resolve_due))
        {
            let _awake = locks.guard();
            if resolve_due {
                resolved_at = Some(now);
                dns_pending = false;
                merge(&mut ips, resolve_hosts().await);
                // Resolving takes a while: decide again on what is true now.
                want = evaluate(&state, &bridge, &store, &clock);
            }
            // Still confirmed on this connection, not merely kept in grace?
            if want.is_ok() && bridge.unconfirmed_since().is_none() {
                net_pending = false;
                let conn = bridge.conn_gen();
                let was_applied = state.applied.get();
                state.dirty.set(true);
                match apply(&ips).await {
                    Ok(added) => {
                        let lost =
                            bridge.conn_gen() != conn || bridge.unconfirmed_since().is_some();
                        if !keeps_after_apply(was_applied, lost) {
                            want = Err("waiting");
                        } else if !was_applied {
                            state.applied.set(true);
                            log.write(
                                "info",
                                &format!("gms: blocked ({} mtalk addresses)", ips.len()),
                            );
                        } else if added > 0 {
                            log.write(
                                "info",
                                &format!(
                                    "gms: {added} mtalk addresses added ({} in all)",
                                    ips.len()
                                ),
                            );
                        }
                    }
                    Err(e) => {
                        log.write("warn", &format!("gms: block failed: {e}"));
                        want = Err("failed");
                    }
                }
            }
        }
        if let Err(reason) = want {
            if state.dirty.get() {
                let _awake = locks.guard();
                match clear().await {
                    Ok(()) => {
                        state.dirty.set(false);
                        if state.applied.replace(false) {
                            log.write("info", &format!("gms: unblocked ({reason})"));
                        }
                    }
                    Err(e) => {
                        log.write("warn", &format!("gms: unblock failed: {e}"));
                        state.applied.set(false);
                        want = Err("clear_failed");
                    }
                }
            } else {
                state.applied.set(false);
            }
        }
        *state.reason.borrow_mut() = want.err().unwrap_or("");
        state.done_gen.set(gen);
        state.done.notify_waiters();

        // While a block is kept unconfirmed, wake once when its grace runs out.
        let deadline = match (state.applied.get(), bridge.unconfirmed_since()) {
            (true, Some(t)) if fired_for != Some(t) => Some((t, t + UNCONFIRMED_GRACE_MS)),
            _ => None,
        };
        // Wait for something that can change the decision. Radio edges, policy
        // rule churn and network changes while no block is in force are not.
        loop {
            tokio::select! {
                _ = &mut updated => {}
                _ = bridge.gms_changed.notified() => {}
                _ = async { clock.until(deadline.unwrap().1).await }, if deadline.is_some() => {
                    fired_for = deadline.map(|d| d.0);
                }
                ev = events.recv(), if events_open => {
                    let mut changed = false;
                    let mut ev = ev;
                    // A network change arrives as a burst of address, route and
                    // rule events: take them all as one.
                    loop {
                        match ev {
                            // A default-network switch made by a policy rule
                            // arrives as Change; other rule churn is Rules.
                            Ok(Event::Change)
                            | Err(broadcast::error::RecvError::Lagged(_)) => changed = true,
                            Ok(_) => {}
                            Err(broadcast::error::RecvError::Closed) => {
                                events_open = false;
                                break;
                            }
                        }
                        ev = match events.try_recv() {
                            Ok(e) => Ok(e),
                            Err(broadcast::error::TryRecvError::Lagged(n)) => {
                                Err(broadcast::error::RecvError::Lagged(n))
                            }
                            Err(_) => break,
                        };
                    }
                    if !changed {
                        continue;
                    }
                    // Cached addresses belong to the old network either way.
                    dns_pending = true;
                    // Re-evaluate only while rules are (or may be) in the
                    // kernel: refresh a block, or retry a failed removal.
                    if !(state.applied.get() || state.dirty.get()) {
                        continue;
                    }
                    net_pending = true;
                }
            }
            break;
        }
    }
}

/// Waits (up to 15 s) for the evaluation that includes setting change `gen`.
pub async fn settle(state: &State, gen: u64) {
    let deadline = tokio::time::Instant::now() + Duration::from_secs(15);
    while state.done_gen.get() < gen {
        let done = state.done.notified();
        tokio::pin!(done);
        done.as_mut().enable();
        if state.done_gen.get() >= gen || tokio::time::timeout_at(deadline, done).await.is_err() {
            break;
        }
    }
}

/// The block's state for the module page. `live` asks GMS whether its own
/// connection is up right now (a dumpsys call, so only on request).
pub async fn report(state: &State, store: &Store, live: bool) -> Value {
    let mut v = json!({
        "block": store.saved.borrow().gms_block.unwrap_or(true),
        "applied": state.applied.get(),
        "reason": *state.reason.borrow(),
        "pending": state.done_gen.get() < state.want_gen.get(),
    });
    if live {
        v["connected"] = match gms_connected().await {
            Some(c) => json!(c),
            None => Value::Null,
        };
    }
    v
}

async fn gms_connected() -> Option<bool> {
    let out = Command::new("dumpsys")
        .args([
            "activity",
            "service",
            "com.google.android.gms/.gcm.GcmService",
        ])
        .stdin(Stdio::null())
        .stderr(Stdio::null())
        .kill_on_drop(true)
        .output();
    let out = tokio::time::timeout(Duration::from_secs(5), out)
        .await
        .ok()?
        .ok()?;
    parse_connected(&String::from_utf8_lossy(&out.stdout))
}

fn parse_connected(dump: &str) -> Option<bool> {
    dump.lines()
        .find_map(|l| l.trim().strip_prefix("Is client connected: "))
        .map(|v| v.trim() == "true")
}

async fn resolve_hosts() -> Vec<IpAddr> {
    let lookups = HOSTS
        .iter()
        .map(|host| crate::conn::resolve_host(host, 443));
    let mut ips = Vec::new();
    for addrs in join_all(lookups).await.into_iter().flatten() {
        for a in addrs {
            if !ips.contains(&a.ip()) {
                ips.push(a.ip());
            }
        }
    }
    ips
}

/// Adds freshly resolved addresses to the ones already known, keeping the most
/// recently seen `MAX_ADDRS`. A failed lookup adds nothing and drops nothing.
fn merge(ips: &mut Vec<IpAddr>, fresh: Vec<IpAddr>) {
    ips.retain(|ip| !fresh.contains(ip));
    ips.extend(fresh);
    let extra = ips.len().saturating_sub(MAX_ADDRS);
    ips.drain(..extra);
}

/// Whether a block stays after its rules were applied. A new block whose
/// connection went away meanwhile was never confirmed: take it down again. One
/// already in force only had its rules refreshed: keep it, within the grace.
fn keeps_after_apply(was_applied: bool, lost: bool) -> bool {
    was_applied || !lost
}

/// The iptables binaries, with whether each is the IPv6 one.
type Tables<'a> = &'a [(&'a str, bool)];
const TABLES: Tables<'static> = &[("iptables", false), ("ip6tables", true)];

fn reject_rules(ips: &[IpAddr], v6: bool) -> Vec<Vec<String>> {
    let rule = |dest: Option<String>, port: &str| {
        let mut r: Vec<String> = ["-A", CHAIN, "-p", "tcp"].map(str::to_owned).to_vec();
        if let Some(d) = dest {
            r.extend(["-d".to_owned(), d]);
        }
        r.extend(
            [
                "--dport",
                port,
                "-j",
                "REJECT",
                "--reject-with",
                "tcp-reset",
            ]
            .map(str::to_owned),
        );
        r
    };
    let mut rules = vec![rule(None, "5228:5230")];
    for ip in ips.iter().filter(|ip| ip.is_ipv6() == v6) {
        rules.push(rule(Some(ip.to_string()), "443"));
    }
    rules
}

fn jump(op: &str, uid: u32) -> Vec<String> {
    let mut a: Vec<String> = vec![op.into(), "OUTPUT".into()];
    if op == "-I" {
        a.push("1".into());
    }
    a.extend(["-m", "owner", "--uid-owner"].map(str::to_owned));
    a.push(uid.to_string());
    a.extend(["-j".to_owned(), CHAIN.to_owned()]);
    a
}

fn args(list: &[&str]) -> Vec<String> {
    list.iter().map(|s| (*s).to_owned()).collect()
}

async fn ipt(bin: &str, a: &[String]) -> io::Result<(bool, String)> {
    let out = Command::new(bin)
        .args(["-w", LOCK_WAIT])
        .args(a)
        .stdin(Stdio::null())
        .stderr(Stdio::null())
        .kill_on_drop(true)
        .output();
    let out = tokio::time::timeout(Duration::from_secs(15), out)
        .await
        .map_err(|_| io::Error::new(io::ErrorKind::TimedOut, format!("{bin} timed out")))??;
    Ok((
        out.status.success(),
        String::from_utf8_lossy(&out.stdout).into_owned(),
    ))
}

async fn must(bin: &str, a: &[String]) -> io::Result<String> {
    match ipt(bin, a).await? {
        (true, out) => Ok(out),
        (false, _) => Err(io::Error::other(format!("{bin} {}", a.join(" ")))),
    }
}

/// Brings the chain to the current addresses and hooks it in for the primary
/// user's GMS; returns how many rules it added. On any failure everything is
/// rolled back.
async fn apply(ips: &[IpAddr]) -> io::Result<usize> {
    let uid = std::fs::metadata(GMS_DATA)
        .map_err(|e| io::Error::other(format!("GMS not found: {e}")))?
        .uid();
    apply_in(TABLES, uid, ips).await
}

async fn apply_in(tables: Tables<'_>, uid: u32, ips: &[IpAddr]) -> io::Result<usize> {
    let result = async {
        let mut added = 0;
        for &(bin, v6) in tables {
            let _ = ipt(bin, &args(&["-N", CHAIN])).await;
            added += sync_chain(bin, &reject_rules(ips, v6)).await?;
            // Hook in exactly this uid: drop jumps for any other (a GMS
            // reinstall changes the uid) and duplicates, add ours if missing.
            let ours = jump("-A", uid);
            let mut hooked = false;
            for rule in hooks(&must(bin, &args(&["-S", "OUTPUT"])).await?) {
                if rule == ours && !hooked {
                    hooked = true;
                } else {
                    must(bin, &unhook(rule)).await?;
                }
            }
            if !hooked {
                must(bin, &jump("-I", uid)).await?;
            }
        }
        Ok(added)
    }
    .await;
    if result.is_err() {
        let _ = clear_in(tables).await;
    }
    result
}

/// Makes the chain hold exactly `want` without ever emptying it: missing rules
/// are appended first, then anything else (stale, duplicate, foreign) is
/// deleted. Returns how many rules it appended.
async fn sync_chain(bin: &str, want: &[Vec<String>]) -> io::Result<usize> {
    let present: Vec<Vec<String>> = must(bin, &args(&["-S", CHAIN]))
        .await?
        .lines()
        .map(|l| l.split_whitespace().map(str::to_owned).collect::<Vec<_>>())
        .filter(|a| a.first().is_some_and(|f| f == "-A") && a.get(1).is_some_and(|c| c == CHAIN))
        .collect();
    let keys: Vec<Option<RuleKey>> = want.iter().map(|r| rule_key(r)).collect();
    let mut added = 0;
    for (rule, key) in want.iter().zip(&keys) {
        if !present.iter().any(|p| rule_key(p) == *key) {
            must(bin, rule).await?;
            added += 1;
        }
    }
    let mut kept: Vec<RuleKey> = Vec::new();
    for rule in present {
        match rule_key(&rule) {
            Some(k) if keys.iter().flatten().any(|w| *w == k) && !kept.contains(&k) => kept.push(k),
            _ => {
                must(bin, &unhook(rule)).await?;
            }
        }
    }
    Ok(added)
}

/// What a chain rule rejects: its destination (None: any) and port range.
type RuleKey = (Option<IpAddr>, String);

/// The key of one of our reject rules, as built by `reject_rules` or as
/// printed by `-S` (`-d 1.2.3.4/32 -p tcp -m tcp --dport 443 -j REJECT
/// --reject-with tcp-reset`); None for anything else.
fn rule_key(rule: &[String]) -> Option<RuleKey> {
    let mut dest = None;
    let (mut port, mut tcp, mut reject, mut reset) = (None, false, false, false);
    let mut it = rule.iter().skip(2);
    while let Some(a) = it.next() {
        match a.as_str() {
            "-d" => {
                let v = it.next()?;
                let (addr, len) = v.split_once('/').unwrap_or((v, ""));
                let ip: IpAddr = addr.parse().ok()?;
                let full = if ip.is_ipv6() { "128" } else { "32" };
                if !(len.is_empty() || len == full) {
                    return None;
                }
                dest = Some(ip);
            }
            "-p" => tcp = it.next()? == "tcp",
            "-m" => {
                if it.next()? != "tcp" {
                    return None;
                }
            }
            "--dport" => port = Some(it.next()?.clone()),
            "-j" => reject = it.next()? == "REJECT",
            "--reject-with" => reset = it.next()? == "tcp-reset",
            _ => return None,
        }
    }
    if !(tcp && reject && reset) {
        return None;
    }
    Some((dest, port?))
}

/// The OUTPUT rules (from `-S OUTPUT`) that jump to the chain.
fn hooks(listing: &str) -> Vec<Vec<String>> {
    listing
        .lines()
        .map(|l| l.split_whitespace().map(str::to_owned).collect::<Vec<_>>())
        .filter(|a| {
            a.first().is_some_and(|f| f == "-A")
                && a.get(1).is_some_and(|c| c == "OUTPUT")
                && a.windows(2).any(|w| w[0] == "-j" && w[1] == CHAIN)
        })
        .collect()
}

/// The `-D` form of a rule as `-S` printed it.
fn unhook(mut rule: Vec<String>) -> Vec<String> {
    rule[0] = "-D".into();
    rule
}

/// Removes the block. Both families are always attempted; it succeeds only
/// when neither OUTPUT chain still jumps to ours (a leftover chain with no
/// jump has no effect).
pub async fn clear() -> io::Result<()> {
    clear_in(TABLES).await
}

async fn clear_in(tables: Tables<'_>) -> io::Result<()> {
    let mut failed = Vec::new();
    for &(bin, _) in tables {
        let result = async {
            for rule in hooks(&must(bin, &args(&["-S", "OUTPUT"])).await?) {
                let _ = ipt(bin, &unhook(rule)).await;
            }
            let _ = ipt(bin, &args(&["-F", CHAIN])).await;
            let _ = ipt(bin, &args(&["-X", CHAIN])).await;
            if hooks(&must(bin, &args(&["-S", "OUTPUT"])).await?).is_empty() {
                Ok(())
            } else {
                Err(io::Error::other(format!("{bin}: jump still present")))
            }
        }
        .await;
        if let Err(e) = result {
            failed.push(e.to_string());
        }
    }
    if failed.is_empty() {
        Ok(())
    } else {
        Err(io::Error::other(failed.join("; ")))
    }
}

/// Blocking variant of `clear` for start-up, exit and the supervisor, outside
/// the runtime. Like `clear`, it succeeds only when neither OUTPUT chain still
/// jumps to ours; returns how many jumps it removed.
pub fn clear_sync() -> io::Result<usize> {
    clear_sync_in(TABLES)
}

fn clear_sync_in(tables: Tables<'_>) -> io::Result<usize> {
    let mut removed = 0;
    let mut failed = Vec::new();
    for &(bin, _) in tables {
        let list = || run_sync(bin, &args(&["-S", "OUTPUT"])).map(|o| hooks(&o));
        let result = (|| {
            for rule in list()? {
                if run_sync(bin, &unhook(rule)).is_ok() {
                    removed += 1;
                }
            }
            let _ = run_sync(bin, &args(&["-F", CHAIN]));
            let _ = run_sync(bin, &args(&["-X", CHAIN]));
            if list()?.is_empty() {
                Ok(())
            } else {
                Err(io::Error::other(format!("{bin}: jump still present")))
            }
        })();
        if let Err(e) = result {
            failed.push(e.to_string());
        }
    }
    if failed.is_empty() {
        Ok(removed)
    } else {
        Err(io::Error::other(failed.join("; ")))
    }
}

/// Runs one iptables call to completion, killing it after 15 s; its stdout on
/// success. The output is drained while it runs, so a long listing cannot
/// stall the child; a read error counts as a failure.
fn run_sync(bin: &str, a: &[String]) -> io::Result<String> {
    use std::io::Read;
    let mut child = std::process::Command::new(bin)
        .args(["-w", LOCK_WAIT])
        .args(a)
        .stdin(Stdio::null())
        .stdout(Stdio::piped())
        .stderr(Stdio::null())
        .spawn()?;
    let mut stdout = child
        .stdout
        .take()
        .ok_or_else(|| io::Error::other("no stdout"))?;
    let reader = std::thread::spawn(move || {
        let mut out = String::new();
        stdout.read_to_string(&mut out).map(|_| out)
    });
    let deadline = std::time::Instant::now() + Duration::from_secs(15);
    let status = loop {
        if let Some(status) = child.try_wait()? {
            break status;
        }
        if std::time::Instant::now() >= deadline {
            let _ = child.kill();
            let _ = child.wait();
            let _ = reader.join();
            return Err(io::Error::new(
                io::ErrorKind::TimedOut,
                format!("{bin} timed out"),
            ));
        }
        std::thread::sleep(Duration::from_millis(20));
    };
    let out = reader
        .join()
        .map_err(|_| io::Error::other("output reader panicked"))??;
    if status.success() {
        Ok(out)
    } else {
        Err(io::Error::other(format!("{bin} {}", a.join(" "))))
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn healthy() -> Value {
        json!({"enabled":true,"mcs":"connected","mcs_down_ms":0})
    }
    fn inputs(status: &Value) -> Inputs<'_> {
        Inputs {
            setting: true,
            server_gms: true,
            online: true,
            unconfirmed_for: None,
            applied: false,
            status,
        }
    }

    #[test]
    fn blocks_only_on_a_fresh_confirmation() {
        let ok = healthy();
        assert_eq!(decide(&inputs(&ok)), Ok(()));
        assert_eq!(
            decide(&Inputs {
                setting: false,
                ..inputs(&ok)
            }),
            Err("off")
        );
        // An older server drops GMS's messages: never block for it.
        assert_eq!(
            decide(&Inputs {
                server_gms: false,
                ..inputs(&ok)
            }),
            Err("server_unsupported")
        );
        // A new connection not yet answered, or offline: do not start a block...
        let waiting = Inputs {
            unconfirmed_for: Some(1),
            ..inputs(&ok)
        };
        assert_eq!(decide(&waiting), Err("waiting"));
        let offline = Inputs {
            online: false,
            ..waiting
        };
        assert_eq!(decide(&offline), Err("offline"));
        // ...but keep one already in force, for the grace period only.
        let kept = Inputs {
            applied: true,
            ..offline
        };
        assert_eq!(decide(&kept), Ok(()));
        let expired = Inputs {
            unconfirmed_for: Some(UNCONFIRMED_GRACE_MS),
            ..kept
        };
        assert_eq!(decide(&expired), Err("offline"));
        // Reconnected to a server that no longer advertises support: lift it.
        let rolled_back = Inputs {
            server_gms: false,
            online: true,
            unconfirmed_for: Some(1),
            applied: true,
            ..inputs(&ok)
        };
        assert_eq!(decide(&rolled_back), Err("server_unsupported"));
    }

    #[test]
    fn judges_relay_health() {
        let check = |v: Value| decide(&inputs(&v));
        assert_eq!(check(json!({"mcs":"unknown"})), Err("takeover_off"));
        assert_eq!(
            check(json!({"enabled":false,"mcs":"stopped"})),
            Err("takeover_off")
        );
        for mcs in ["auth_failed", "stopped", "something_new"] {
            assert_eq!(check(json!({"enabled":true,"mcs":mcs})), Err("relay_down"));
        }
        assert_eq!(
            check(json!({"enabled":true,"mcs":"error","mcs_down_ms":60_000})),
            Ok(())
        );
        assert_eq!(
            check(json!({"enabled":true,"mcs":"error","mcs_down_ms":DOWN_GRACE_MS})),
            Err("relay_down")
        );
        assert_eq!(
            check(json!({"enabled":true,"mcs":"connected"})),
            Err("relay_down")
        );
        // Reconnecting without a known outage length: do not trust it.
        assert_eq!(
            check(json!({"enabled":true,"mcs":"connecting"})),
            Err("relay_down")
        );
    }

    #[test]
    fn builds_rules_per_family() {
        let ips: Vec<IpAddr> = vec![
            "142.250.107.188".parse().unwrap(),
            "2404:6800::bc".parse().unwrap(),
        ];
        let v4 = reject_rules(&ips, false);
        assert_eq!(v4.len(), 2);
        assert_eq!(
            v4[0].join(" "),
            "-A XPUSH_GMS -p tcp --dport 5228:5230 -j REJECT --reject-with tcp-reset"
        );
        assert_eq!(
            v4[1].join(" "),
            "-A XPUSH_GMS -p tcp -d 142.250.107.188 --dport 443 -j REJECT --reject-with tcp-reset"
        );
        let v6 = reject_rules(&ips, true);
        assert_eq!(v6.len(), 2);
        assert!(v6[1].join(" ").contains("-d 2404:6800::bc --dport 443"));
        assert_eq!(
            jump("-I", 10132).join(" "),
            "-I OUTPUT 1 -m owner --uid-owner 10132 -j XPUSH_GMS"
        );
    }

    #[test]
    fn finds_only_our_jumps() {
        let listing = "-P OUTPUT ACCEPT\n\
            -A OUTPUT -m owner --uid-owner 10132 -j XPUSH_GMS\n\
            -A OUTPUT -j oem_out\n\
            -A OUTPUT -m owner --uid-owner 1010132 -j XPUSH_GMS\n\
            -A OUTPUT -j XPUSH_GMSX\n\
            -A XPUSH_GMS -p tcp -j REJECT\n";
        let found = hooks(listing);
        // `-S` prints a jump the way `jump("-A", uid)` builds it.
        assert_eq!(found[0], jump("-A", 10132));
        let cmds: Vec<String> = found.into_iter().map(|r| unhook(r).join(" ")).collect();
        assert_eq!(
            cmds,
            vec![
                "-D OUTPUT -m owner --uid-owner 10132 -j XPUSH_GMS",
                "-D OUTPUT -m owner --uid-owner 1010132 -j XPUSH_GMS"
            ]
        );
    }

    /// A stand-in for iptables that keeps OUTPUT's jumps to our chain and the
    /// chain's rules (printed the way `-S` prints them) in files, and fails any
    /// call whose arguments contain the text in `<name>.failon`.
    fn fake_iptables(dir: &std::path::Path, name: &str) -> String {
        let path = dir.join(name);
        let script = r#"#!/bin/sh
d=$(dirname "$0"); n=$(basename "$0"); state="$d/$n.state"; chain="$d/$n.chain"
touch "$state" "$chain"
case "$n" in *6) plen=128;; *) plen=32;; esac
[ "$1" = "-w" ] && shift 2
all="$*"; echo "$all" >> "$d/$n.calls"
if [ -s "$d/$n.failon" ] && case "$all" in *"$(cat "$d/$n.failon")"*) true;; *) false;; esac; then exit 1; fi
case "$1 $2" in
  "-S OUTPUT") echo "-P OUTPUT ACCEPT"; [ -e "$d/$n.big" ] && yes "-A OUTPUT -j oem_out" | head -n 8000; cat "$state";;
  "-I OUTPUT") shift 3; echo "-A OUTPUT $*" >> "$state";;
  "-D OUTPUT") shift 2; grep -vxF -- "-A OUTPUT $*" "$state" > "$state.t"; mv "$state.t" "$state";;
  "-S XPUSH_GMS") echo "-N XPUSH_GMS"; cat "$chain";;
  "-A XPUSH_GMS") echo "$all" | sed -E "s#^-A XPUSH_GMS -p tcp -d ([^ ]+) #-A XPUSH_GMS -d \\1/$plen -p tcp #; s# --dport # -m tcp --dport #" >> "$chain";;
  "-D XPUSH_GMS") shift 2; awk -v r="-A XPUSH_GMS $*" '!x && $0 == r { x = 1; next } { print }' "$chain" > "$chain.t"; mv "$chain.t" "$chain";;
  "-F XPUSH_GMS") : > "$chain";;
  "-X XPUSH_GMS") rm -f "$chain";;
esac
exit 0
"#;
        std::fs::write(&path, script).unwrap();
        use std::os::unix::fs::PermissionsExt;
        std::fs::set_permissions(&path, std::fs::Permissions::from_mode(0o755)).unwrap();
        path.to_str().unwrap().to_owned()
    }

    fn jumps(dir: &std::path::Path, name: &str) -> String {
        std::fs::read_to_string(dir.join(format!("{name}.state"))).unwrap_or_default()
    }

    fn chain(dir: &std::path::Path, name: &str) -> String {
        std::fs::read_to_string(dir.join(format!("{name}.chain"))).unwrap_or_default()
    }

    fn calls(dir: &std::path::Path, name: &str) -> String {
        std::fs::read_to_string(dir.join(format!("{name}.calls"))).unwrap_or_default()
    }

    #[tokio::test]
    async fn a_refresh_never_empties_the_chain() {
        let dir = tempfile_dir("refresh");
        let (v4, v6) = (fake_iptables(&dir, "ipt4"), fake_iptables(&dir, "ipt6"));
        let tables: &[(&str, bool)] = &[(&v4, false), (&v6, true)];
        let a: IpAddr = "142.250.107.188".parse().unwrap();
        let b: IpAddr = "64.233.189.188".parse().unwrap();
        let c: IpAddr = "2404:6800:4008:c07::bc".parse().unwrap();
        assert_eq!(apply_in(tables, 10132, &[a]).await.unwrap(), 3);
        let port = "-A XPUSH_GMS -p tcp -m tcp --dport 5228:5230 -j REJECT --reject-with tcp-reset";
        let rule_a =
            "-A XPUSH_GMS -d 142.250.107.188/32 -p tcp -m tcp --dport 443 -j REJECT --reject-with tcp-reset";
        assert_eq!(chain(&dir, "ipt4"), format!("{port}\n{rule_a}\n"));
        let before = calls(&dir, "ipt4").len();

        // New addresses go in before anything comes out; nothing is flushed,
        // and a duplicate port rule goes without the port ever being open.
        std::fs::write(
            dir.join("ipt4.chain"),
            format!("{port}\n{port}\n{rule_a}\n"),
        )
        .unwrap();
        assert_eq!(apply_in(tables, 10132, &[b, c]).await.unwrap(), 2);
        let later = calls(&dir, "ipt4")[before..].to_owned();
        assert!(!later.contains("-F"), "{later}");
        let add_b = later.find("-A XPUSH_GMS -p tcp -d 64.233.189.188").unwrap();
        let drop_a = later.find("-D XPUSH_GMS -d 142.250.107.188/32").unwrap();
        assert!(add_b < drop_a, "{later}");
        // Only the duplicate port rule was deleted, the other stayed in place.
        assert_eq!(
            later
                .lines()
                .filter(|l| l.starts_with("-D XPUSH_GMS -p tcp"))
                .count(),
            1,
            "{later}"
        );
        assert_eq!(
            chain(&dir, "ipt4"),
            format!(
                "{port}\n-A XPUSH_GMS -d 64.233.189.188/32 -p tcp -m tcp --dport 443 -j REJECT --reject-with tcp-reset\n"
            )
        );
        assert!(chain(&dir, "ipt6").contains("-d 2404:6800:4008:c07::bc/128 -p tcp"));

        // Unchanged: a pure check, no edits.
        let before = calls(&dir, "ipt4").len();
        assert_eq!(apply_in(tables, 10132, &[b, c]).await.unwrap(), 0);
        let later = calls(&dir, "ipt4")[before..].to_owned();
        assert!(
            !later.contains("XPUSH_GMS -p") && !later.contains("-D "),
            "{later}"
        );
    }

    #[test]
    fn reads_listed_rules() {
        let key = |l: &str| rule_key(&l.split_whitespace().map(str::to_owned).collect::<Vec<_>>());
        let tail = "-p tcp -m tcp --dport 443 -j REJECT --reject-with tcp-reset";
        assert_eq!(
            key(&format!("-A XPUSH_GMS -d 108.177.98.188/32 {tail}")),
            Some((Some("108.177.98.188".parse().unwrap()), "443".into()))
        );
        assert_eq!(
            key(&format!(
                "-A XPUSH_GMS -d 2404:6800:4008:c07::bc/128 {tail}"
            )),
            Some((
                Some("2404:6800:4008:c07::bc".parse().unwrap()),
                "443".into()
            ))
        );
        assert_eq!(
            key("-A XPUSH_GMS -p tcp -m tcp --dport 5228:5230 -j REJECT --reject-with tcp-reset"),
            Some((None, "5228:5230".into()))
        );
        // Built and listed forms agree.
        let ips: Vec<IpAddr> = vec!["108.177.98.188".parse().unwrap()];
        assert_eq!(
            rule_key(&reject_rules(&ips, false)[1]),
            key(&format!("-A XPUSH_GMS -d 108.177.98.188/32 {tail}"))
        );
        // Anything else is not ours and gets removed.
        for other in [
            format!("-A XPUSH_GMS -d 108.177.98.0/24 {tail}"),
            "-A XPUSH_GMS -p tcp -m tcp --dport 443 -j ACCEPT".to_owned(),
            "-A XPUSH_GMS -p tcp -m tcp --dport 443 -j REJECT".to_owned(),
            "-A XPUSH_GMS -p udp -m udp --dport 443 -j REJECT --reject-with tcp-reset".to_owned(),
            format!("-A XPUSH_GMS -m owner --uid-owner 1 {tail}"),
            "-A XPUSH_GMS -p tcp -j REJECT --reject-with tcp-reset".to_owned(),
        ] {
            assert_eq!(key(&other), None, "{other}");
        }
    }

    #[test]
    fn keeps_addresses_from_every_network() {
        let ip = |i: u32| IpAddr::from(std::net::Ipv4Addr::from(i));
        let mut ips = vec![ip(1), ip(2)];
        merge(&mut ips, vec![ip(2), ip(3)]);
        assert_eq!(ips, vec![ip(1), ip(2), ip(3)]);
        // A failed lookup changes nothing.
        merge(&mut ips, vec![]);
        assert_eq!(ips, vec![ip(1), ip(2), ip(3)]);
        // Over the cap, the longest unseen go first.
        merge(&mut ips, (10..10 + MAX_ADDRS as u32).map(ip).collect());
        assert_eq!(ips.len(), MAX_ADDRS);
        assert_eq!(ips[0], ip(10));
        merge(&mut ips, vec![ip(10), ip(1000)]);
        assert_eq!(ips.len(), MAX_ADDRS);
        assert_eq!(ips[MAX_ADDRS - 2..], [ip(10), ip(1000)]);
        assert_eq!(ips[0], ip(12));
    }

    #[test]
    fn a_refreshed_block_survives_a_dropped_connection() {
        // Rules refreshed for a block in force: kept, the grace applies.
        assert!(keeps_after_apply(true, true));
        // A new block whose connection went away meanwhile: never confirmed.
        assert!(!keeps_after_apply(false, true));
        assert!(keeps_after_apply(false, false));
    }

    #[tokio::test]
    async fn applies_and_clears_both_families() {
        let dir = tempfile_dir("apply");
        let (v4, v6) = (fake_iptables(&dir, "ipt4"), fake_iptables(&dir, "ipt6"));
        let tables: &[(&str, bool)] = &[(&v4, false), (&v6, true)];
        let ips: Vec<IpAddr> = vec!["142.250.107.188".parse().unwrap()];
        // A stale jump for an old uid is replaced by ours.
        std::fs::write(
            dir.join("ipt4.state"),
            "-A OUTPUT -m owner --uid-owner 99 -j XPUSH_GMS\n",
        )
        .unwrap();
        apply_in(tables, 10132, &ips).await.unwrap();
        let ours = "-A OUTPUT -m owner --uid-owner 10132 -j XPUSH_GMS\n";
        assert_eq!(jumps(&dir, "ipt4"), ours);
        assert_eq!(jumps(&dir, "ipt6"), ours);
        // Applying again keeps exactly one jump.
        apply_in(tables, 10132, &ips).await.unwrap();
        assert_eq!(jumps(&dir, "ipt4"), ours);
        clear_in(tables).await.unwrap();
        assert_eq!(jumps(&dir, "ipt4"), "");
        assert_eq!(jumps(&dir, "ipt6"), "");
    }

    #[tokio::test]
    async fn a_failed_apply_rolls_back() {
        let dir = tempfile_dir("rollback");
        let (v4, v6) = (fake_iptables(&dir, "ipt4"), fake_iptables(&dir, "ipt6"));
        let tables: &[(&str, bool)] = &[(&v4, false), (&v6, true)];
        // IPv4 gets hooked in, then the IPv6 jump fails: nothing may stay behind.
        std::fs::write(dir.join("ipt6.failon"), "-I OUTPUT").unwrap();
        assert!(apply_in(tables, 10132, &[]).await.is_err());
        let calls4 = std::fs::read_to_string(dir.join("ipt4.calls")).unwrap();
        assert!(calls4.contains("-I OUTPUT 1 -m owner --uid-owner 10132"));
        assert_eq!(jumps(&dir, "ipt4"), "");
        assert_eq!(jumps(&dir, "ipt6"), "");
    }

    #[tokio::test]
    async fn clear_reports_a_jump_it_could_not_remove() {
        let dir = tempfile_dir("clearfail");
        let (v4, v6) = (fake_iptables(&dir, "ipt4"), fake_iptables(&dir, "ipt6"));
        let tables: &[(&str, bool)] = &[(&v4, false), (&v6, true)];
        apply_in(tables, 10132, &[]).await.unwrap();
        std::fs::write(dir.join("ipt4.failon"), "-D OUTPUT").unwrap();
        assert!(clear_in(tables).await.is_err());
        // IPv6 was still cleared although IPv4 failed.
        assert_eq!(jumps(&dir, "ipt6"), "");
        std::fs::remove_file(dir.join("ipt4.failon")).unwrap();
        clear_in(tables).await.unwrap();
        assert_eq!(jumps(&dir, "ipt4"), "");
    }

    #[test]
    fn sync_clear_is_verified() {
        let dir = tempfile_dir("sync");
        let (v4, v6) = (fake_iptables(&dir, "ipt4"), fake_iptables(&dir, "ipt6"));
        let tables: &[(&str, bool)] = &[(&v4, false), (&v6, true)];
        let hook = "-A OUTPUT -m owner --uid-owner 10132 -j XPUSH_GMS\n";
        std::fs::write(dir.join("ipt4.state"), hook).unwrap();
        std::fs::write(dir.join("ipt6.state"), hook).unwrap();
        // Cannot list OUTPUT: that is a failure, not "nothing to remove".
        std::fs::write(dir.join("ipt4.failon"), "-S OUTPUT").unwrap();
        assert!(clear_sync_in(tables).is_err());
        assert_eq!(jumps(&dir, "ipt6"), "", "the other family is still cleared");
        std::fs::remove_file(dir.join("ipt4.failon")).unwrap();
        assert_eq!(clear_sync_in(tables).unwrap(), 1);
        assert_eq!(jumps(&dir, "ipt4"), "");
    }

    #[test]
    fn sync_clear_drains_a_long_listing() {
        let dir = tempfile_dir("big");
        let (v4, v6) = (fake_iptables(&dir, "ipt4"), fake_iptables(&dir, "ipt6"));
        let tables: &[(&str, bool)] = &[(&v4, false), (&v6, true)];
        std::fs::write(dir.join("ipt4.big"), "").unwrap();
        let hook = "-A OUTPUT -m owner --uid-owner 10132 -j XPUSH_GMS\n";
        std::fs::write(dir.join("ipt4.state"), hook).unwrap();
        // ~180 KB of other rules: more than a pipe holds.
        assert_eq!(clear_sync_in(tables).unwrap(), 1);
        assert_eq!(jumps(&dir, "ipt4"), "");
    }

    fn tempfile_dir(tag: &str) -> std::path::PathBuf {
        let dir = std::env::temp_dir().join(format!("xpushd-gms-{tag}-{}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).unwrap();
        dir
    }

    #[test]
    fn reads_gms_connection_state() {
        let dump =
            "  Client:\n    DeviceID: 1\n    Not connected\n    Is client connected: false\n";
        assert_eq!(parse_connected(dump), Some(false));
        assert_eq!(parse_connected("Is client connected: true"), Some(true));
        assert_eq!(parse_connected("nothing"), None);
    }
}

use super::*;

fn online(key: &str) -> Heartbeat {
    let mut h = Heartbeat::new(Networks::new(), Limits::default());
    h.connected(key, 0, 100);
    h
}
fn backstop(h: &mut Heartbeat) -> u64 {
    let at = h.deadline(h.last_io).unwrap();
    assert_eq!(h.alarm(at), Some(Ping::Backstop));
    at
}
fn prepare_probe(h: &mut Heartbeat) {
    for _ in 0..3 {
        let at = backstop(h);
        assert!(h.pong(at + 1));
    }
}
#[test]
fn deadline_follows_all_traffic_and_pending_pong_disarms() {
    let mut h = online("mobile");
    assert_eq!(h.deadline(h.last_io), Some(240_000));
    h.traffic(18_234);
    assert_eq!(h.alarm(258_233), None);
    assert_eq!(h.alarm(258_234), Some(Ping::Backstop));
    assert_eq!(h.deadline(h.last_io), None);
    assert_eq!(h.radio(500_000), None);
    assert!(h.pong(268_234));
    assert_eq!(h.deadline(h.last_io), Some(508_234));
    assert!(!h.pong(268_235));
}
#[test]
fn radio_three_quarters_minimum_and_same_second_debounce() {
    let mut h = online("mobile");
    assert_eq!(h.radio(179_999), None);
    assert_eq!(h.radio(180_000), Some(Ping::Piggyback));
    h.traffic(180_005);
    assert!(h.pong(180_010));
    assert_eq!(h.nets["mobile"].successes, 1);
    h.nets.get_mut("mobile").unwrap().t = 60;
    h.traffic(180_500);
    assert_eq!(h.radio(240_499), None);
    assert_eq!(h.radio(240_500), None);
    assert_eq!(h.radio(241_000), Some(Ping::Piggyback));
    assert!(!h.pong(251_001));
    h.lost(251_001, true);
    h.connected("mobile", 251_002, 100);
    // Already at the floor: nothing to lower, so no lock either.
    let n = &h.nets["mobile"];
    assert_eq!((n.t, n.successes, n.locked_until), (60, 0, 0));
}

#[test]
fn frequent_radio_wakes_raise_t_to_each_network_cap() {
    for (key, cap) in [("mobile", 1680), ("wifi:aa", 3600), ("tun0", 600)] {
        let mut h = online(key);
        let mut now = 0;
        let mut gaps = [30_000, 45_000, 60_000].into_iter().cycle();
        let mut radio_at = gaps.next().unwrap();
        for _ in 0..10_000 {
            let due = h.deadline(now).unwrap();
            let t = h.nets[key].t;
            now = due.min(radio_at);
            let ping = if now == radio_at {
                radio_at += gaps.next().unwrap();
                h.radio(now)
            } else {
                h.alarm(now)
            };
            let Some(kind) = ping else { continue };
            // Normal cycles must learn from radio alone in this traffic pattern.
            assert_ne!(kind, Ping::Backstop);
            assert!(h.pong(now));
            if kind == Ping::Probe {
                assert_eq!(h.nets[key].t, (t + 120.max(t.div_ceil(4))).min(cap));
                assert_eq!(h.nets[key].successes, 0);
            }
            if h.nets[key].t == cap && h.nets[key].successes == 3 {
                break;
            }
        }
        assert_eq!((h.nets[key].t, h.nets[key].successes), (cap, 3));
        assert_eq!(h.deadline(now), Some(now + cap * 1000));
    }
}

#[test]
fn probe_waits_for_full_idle_and_first_eligible_radio_can_win() {
    for success in [true, false] {
        let mut h = online("mobile");
        h.nets.get_mut("mobile").unwrap().t = 601;
        prepare_probe(&mut h);
        let last = h.last_io;
        assert_eq!(h.radio(last + 601_000), None);
        h.traffic(last + 602_000);
        let due = last + 602_000 + 752_000; // ceil(601 / 4) = 151
        assert_eq!(h.deadline(last + 602_000), Some(due));
        assert_eq!(h.alarm(due - 1), None);
        assert_eq!(h.radio(due - 1), None);
        assert_eq!(h.radio(due), Some(Ping::Probe));
        assert_eq!(h.alarm(due), None);
        assert_eq!(h.radio(due + 1), None);
        if success {
            assert!(h.pong(due + 10_000));
            assert_eq!((h.nets["mobile"].t, h.nets["mobile"].successes), (752, 0));
        } else {
            assert!(!h.pong(due + 10_001));
            h.lost(due + 10_001, true);
            h.connected("mobile", due + 11_000, 501);
            let n = &h.nets["mobile"];
            assert_eq!(
                (n.t, n.successes, n.locked_until),
                (601, 0, 501 + LOCK_SECS)
            );
        }
    }
}

#[test]
fn lock_allows_normal_radio_until_expiry_then_suppresses_it() {
    let mut h = online("mobile");
    let end = 86_400_000;
    let n = h.nets.get_mut("mobile").unwrap();
    n.lock_boot_ms = end;
    n.successes = 3;
    h.traffic(end - 180_001);
    assert_eq!(h.radio(end - 1), Some(Ping::Piggyback));
    assert!(h.pong(end - 1));
    assert_eq!(h.nets["mobile"].successes, 3);
    assert_eq!(h.radio(end + 240_000), None);
    assert_eq!(h.alarm(end + 359_999), Some(Ping::Probe));

    // A normal alarm delivered late across expiry must still wait for the probe target.
    let mut h = online("mobile");
    let n = h.nets.get_mut("mobile").unwrap();
    n.lock_boot_ms = end;
    n.successes = 3;
    h.traffic(end - 250_000);
    assert_eq!(h.deadline(end - 250_000), Some(end - 10_000));
    assert_eq!(h.alarm(end), None);
    assert_eq!(h.deadline(end), Some(end + 110_000));
    assert_eq!(h.radio(end + 110_000), Some(Ping::Probe));
}

#[test]
fn failed_piggyback_drops_below_its_own_idle_at_once() {
    let mut h = online("mobile");
    let n = h.nets.get_mut("mobile").unwrap();
    (n.t, n.successes) = (965, 2);
    let at = h.last_io + 723_750;
    assert_eq!(h.radio(at), Some(Ping::Piggyback));
    h.lost(at + 10_001, true);
    h.connected("mobile", at + 11_000, 101);
    // Gone within 723 s of silence: 723 - ceil(723 / 4) = 542, not 965 - 242.
    let n = &h.nets["mobile"];
    assert_eq!(
        (n.t, n.successes, n.locked_until),
        (542, 0, 101 + LOCK_SECS)
    );
}
#[test]
fn three_backstops_unlock_one_probe_and_success_applies_step() {
    let mut h = online("wifi:aa");
    prepare_probe(&mut h);
    let before = h.last_io;
    assert_eq!(h.deadline(h.last_io), Some(before + 360_000));
    assert_eq!(h.alarm(before + 240_000), None);
    assert_eq!(h.alarm(before + 360_000), Some(Ping::Probe));
    assert!(h.pong(before + 360_010));
    assert_eq!(h.nets["wifi:aa"].t, 360);
    assert_eq!(h.nets["wifi:aa"].successes, 0);
}
#[test]
fn failed_probe_locks_only_this_key_for_a_week_and_expires_after_suspend() {
    let mut h = online("mobile");
    prepare_probe(&mut h);
    let at = h.deadline(h.last_io).unwrap();
    assert_eq!(h.alarm(at), Some(Ping::Probe));
    let failed = at + 10_000;
    h.lost(failed, true);
    assert_eq!(h.nets["mobile"].locked_until, 0);
    h.connected("mobile", failed + 100, 300);
    let n = &h.nets["mobile"];
    assert_eq!(
        (n.t, n.locked_until, n.successes),
        (240, 300 + LOCK_SECS, 0)
    );
    h.connected("wifi:bb", failed + 200, 300);
    assert_eq!(h.nets["wifi:bb"].locked_until, 0);
    h.connected("mobile", failed + 300, 300);
    prepare_probe(&mut h);
    assert_eq!(h.deadline(h.last_io).unwrap() - h.last_io, 240_000);
    h.traffic(failed + 100 + LOCK_SECS * 1000 - 240_001);
    assert_eq!(h.deadline(h.last_io).unwrap() - h.last_io, 240_000);
    h.traffic(failed + 100 + LOCK_SECS * 1000);
    assert_eq!(h.deadline(h.last_io).unwrap() - h.last_io, 360_000);
}
#[test]
fn probe_lost_to_a_network_change_or_slow_reconnect_does_not_lock() {
    for scenario in 0..3 {
        let mut h = online("mobile");
        prepare_probe(&mut h);
        let at = h.deadline(h.last_io).unwrap();
        assert_eq!(h.alarm(at), Some(Ping::Probe));
        match scenario {
            0 => {
                h.lost(at + 50, false);
                h.connected("mobile", at + 100, 100);
            }
            1 => {
                h.lost(at + 10_000, true);
                h.connected("mobile", at + 25_001, 100);
            }
            _ => {
                h.lost(at + 10_000, true);
                h.connect_failed();
                h.connected("mobile", at + 11_000, 100);
            }
        }
        let n = &h.nets["mobile"];
        // Not locked, but three fresh successes are needed before the next probe.
        assert_eq!((n.t, n.locked_until, n.successes), (240, 0, 0));
        assert_eq!(h.deadline(h.last_io).unwrap() - h.last_io, 240_000);
    }
}
#[test]
fn bounds_for_every_interface_and_partial_last_step() {
    for (key, max) in [
        ("wifi", 3600),
        ("wifi:mac", 3600),
        ("tun0", 600),
        ("mobile", 1680),
    ] {
        let mut h = online(key);
        h.nets.get_mut(key).unwrap().t = max - 30;
        prepare_probe(&mut h);
        let at = h.deadline(h.last_io).unwrap();
        assert_eq!(at - h.last_io, max * 1000);
        assert_eq!(h.alarm(at), Some(Ping::Probe));
        h.pong(at);
        assert_eq!(h.nets[key].t, max);
        prepare_probe(&mut h);
        assert_eq!(h.deadline(h.last_io).unwrap() - h.last_io, max * 1000);
        backstop(&mut h);
    }
}
fn timeout(h: &mut Heartbeat) -> u64 {
    let at = backstop(h) + 10_000;
    h.lost(at, true);
    at
}
#[test]
fn one_fast_reconnect_takes_a_quarter_off_and_locks_unless_at_floor() {
    // 2373 s is the home Wi-Fi interval seen failing in the field; it now drops in one go.
    for (initial, expected) in [(240, 180), (120, 90), (80, 60), (60, 60), (2373, 1779)] {
        let mut h = online("wifi:aa");
        h.nets.get_mut("wifi:aa").unwrap().t = initial;
        let at = timeout(&mut h);
        h.connected("wifi:aa", at + 15_000, 200);
        let n = &h.nets["wifi:aa"];
        let lock = if expected < initial {
            200 + LOCK_SECS
        } else {
            0
        };
        assert_eq!((n.t, n.locked_until), (expected, lock));
    }
}
#[test]
fn late_alarm_failure_is_not_evidence_against_t() {
    for (late, expected) in [(60_999, 1350), (61_000, 1800)] {
        let mut h = online("wifi:aa");
        h.nets.get_mut("wifi:aa").unwrap().t = 1800;
        let due = h.deadline(h.last_io).unwrap();
        assert_eq!(h.alarm(due + late), Some(Ping::Backstop));
        h.lost(due + late + 10_000, true);
        h.connected("wifi:aa", due + late + 11_000, 200);
        assert_eq!(h.nets["wifi:aa"].t, expected);
    }
}
#[test]
fn rekey_keeps_the_connection_idle_time() {
    let mut h = online("wifi");
    h.traffic(100_000);
    h.rekey("wifi:aa", 200_000, 300);
    // The new key's T counts from the last real traffic, not from the rekey.
    assert_eq!(h.deadline(200_000), Some(340_000));
    assert_eq!(h.alarm(340_000), Some(Ping::Backstop));
    h.lost(350_000, true);
    h.connected("wifi:aa", 351_000, 300);
    assert_eq!(h.nets["wifi:aa"].t, 180);
}
#[test]
fn slow_failed_or_other_network_reconnect_is_not_evidence() {
    for scenario in 0..4 {
        let mut h = online("mobile");
        match scenario {
            0 => {
                let at = timeout(&mut h);
                h.connected("mobile", at + 15_001, 100);
            }
            1 => {
                let at = timeout(&mut h);
                h.connect_failed();
                h.connected("mobile", at + 1000, 100);
            }
            2 => {
                let at = timeout(&mut h);
                h.connected("wifi", at + 10, 100);
                h.connected("mobile", at + 20, 100);
            }
            _ => {
                let at = backstop(&mut h);
                h.lost(at + 50, false);
                h.connected("mobile", at + 100, 100);
            }
        }
        let n = &h.nets["mobile"];
        assert_eq!((n.t, n.locked_until), (240, 0));
    }
}
#[test]
fn restore_after_restart_reboot_and_expiry() {
    let mut h = online("mobile");
    prepare_probe(&mut h);
    let at = h.deadline(h.last_io).unwrap();
    h.alarm(at);
    h.lost(at + 10_000, true);
    h.connected("mobile", at + 10_000, 1000);
    let saved = serde_json::to_vec(&h.nets).unwrap();
    // State written by 0.16.1 and earlier still loads; the old counter is simply dropped.
    let mut old: serde_json::Value = serde_json::from_slice(&saved).unwrap();
    old["mobile"]["evidence"] = 1.into();
    let mut nets: Networks = serde_json::from_value(old).unwrap();
    assert_eq!(nets, h.nets);
    restore_locks(&mut nets, true, at + 10_000, 999_999);
    assert_eq!(nets["mobile"].lock_boot_ms, at + 10_000 + LOCK_SECS * 1000);
    let mut skewed = nets.clone();
    restore_locks(&mut skewed, false, 1000, 0);
    assert_eq!(skewed["mobile"].lock_boot_ms, 1000 + LOCK_SECS * 1000);
    restore_locks(&mut nets, false, 1000, 1000 + LOCK_SECS - 3);
    assert_eq!(nets["mobile"].lock_boot_ms, 4000);
    restore_locks(&mut nets, true, 4000, 1);
    assert_eq!(nets["mobile"].locked_until, 0);
    restore_locks(&mut nets, false, 100, 99_999);
    assert_eq!(nets["mobile"].lock_boot_ms, 0);
}
#[test]
fn reconnect_schedule_expedite_floor_radio_limit_and_auth() {
    let mut b = Backoff::default();
    for (i, delay) in [5, 15, 60, 300, 900, 900].into_iter().enumerate() {
        let now = (i as u64 + 1) * 1_000_000;
        b.start(now);
        b.failed(now + 300);
        assert_eq!(b.due, now + 300 + delay * 1000);
        b.expedite(now + 1000, false);
        if i < 2 {
            assert_eq!(b.due, now + 5000);
        } else {
            assert_eq!(b.due, now + 300 + delay * 1000);
        }
    }
    b.expedite(6_000_050, true);
    assert_eq!((b.failures, b.due), (0, 6_005_000));
    b.auth_failed = true;
    b.expedite(9_000_000, true);
    assert_eq!(b.due, 6_005_000);
}

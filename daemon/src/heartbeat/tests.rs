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
    // One failure is not enough to act on.
    let n = &h.nets["mobile"];
    assert_eq!(
        (n.t, n.successes, n.evidence, n.locked_until),
        (60, 0, 1, 0)
    );
}

#[test]
fn frequent_radio_wakes_raise_t_to_each_network_cap() {
    for (key, cap) in [("mobile", 1680), ("wifi:aa", 1800), ("tun0", 600)] {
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
                (n.t, n.successes, n.probe_fails, n.locked_until),
                (601, 0, 1, 501 + SHORT_LOCK_SECS)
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
fn second_failure_sets_the_new_interval_from_its_own_idle() {
    let mut h = online("mobile");
    let n = h.nets.get_mut("mobile").unwrap();
    (n.t, n.successes) = (965, 2);
    let at = h.last_io + 723_750;
    assert_eq!(h.radio(at), Some(Ping::Piggyback));
    h.lost(at + 10_001, true);
    h.connected("mobile", at + 11_000, 101);
    let n = &h.nets["mobile"];
    assert_eq!(
        (n.t, n.successes, n.evidence, n.locked_until),
        (965, 0, 1, 0)
    );
    // The second one goes out at T: 965 - ceil(965 / 4) = 723, where the first one's 723 s
    // of silence would have given 542.
    let at = timeout(&mut h);
    h.connected("mobile", at + 1000, 101);
    let n = &h.nets["mobile"];
    assert_eq!(
        (n.t, n.evidence, n.locked_until),
        (723, 0, 101 + SHORT_LOCK_SECS)
    );
}
#[test]
fn after_one_failure_the_next_ping_waits_out_the_failed_silence() {
    // A path that drops connections after 1500 s of silence, with T at 1800 s: an early
    // piggyback at 1350 s would pass and wipe the evidence every time.
    let mut h = online("wifi:aa");
    h.nets.get_mut("wifi:aa").unwrap().t = 1800;
    let at = timeout(&mut h);
    h.connected("wifi:aa", at + 1000, 100);
    let start = h.last_io;
    assert_eq!(h.radio(start + 1_350_000), None);
    assert_eq!(h.radio(start + 1_799_999), None);
    assert_eq!(h.alarm(start + 1_800_000), Some(Ping::Backstop));
    h.lost(start + 1_810_000, true);
    h.connected("wifi:aa", start + 1_811_000, 100);
    assert_eq!(h.nets["wifi:aa"].t, 1350);

    // A first failure below T only holds the next ping back to that silence.
    let mut h = online("wifi:aa");
    h.nets.get_mut("wifi:aa").unwrap().t = 1800;
    let at = h.last_io + 1_400_000;
    assert_eq!(h.radio(at), Some(Ping::Piggyback));
    h.lost(at + 10_000, true);
    h.connected("wifi:aa", at + 11_000, 100);
    let start = h.last_io;
    assert_eq!(h.radio(start + 1_399_999), None);
    assert_eq!(h.radio(start + 1_400_000), Some(Ping::Piggyback));
    // Surviving that silence clears the evidence and the usual threshold is back.
    assert!(h.pong(start + 1_400_100));
    assert_eq!(h.nets["wifi:aa"].evidence, 0);
    let start = h.last_io;
    assert_eq!(h.radio(start + 1_350_000), Some(Ping::Piggyback));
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
fn failed_probe_locks_a_day_then_a_week_and_only_this_key() {
    let mut h = online("mobile");
    let fail_probe = |h: &mut Heartbeat, wall: u64| {
        let at = h.deadline(h.last_io).unwrap();
        assert_eq!(h.alarm(at), Some(Ping::Probe));
        h.lost(at + 10_000, true);
        h.connected("mobile", at + 10_100, wall);
        at + 10_100
    };
    prepare_probe(&mut h);
    let first = fail_probe(&mut h, 300);
    let n = &h.nets["mobile"];
    assert_eq!(
        (n.t, n.probe_fails, n.locked_until, n.successes),
        (240, 1, 300 + SHORT_LOCK_SECS, 0)
    );
    h.connected("wifi:bb", first + 100, 300);
    assert_eq!(h.nets["wifi:bb"].locked_until, 0);
    h.connected("mobile", first + 200, 300);
    prepare_probe(&mut h);
    assert_eq!(h.deadline(h.last_io).unwrap() - h.last_io, 240_000);
    // Once the day is over the same target is tried again; failing twice means a week.
    h.traffic(first + SHORT_LOCK_SECS * 1000 - 240_000);
    let second = fail_probe(&mut h, 90_000);
    let n = &h.nets["mobile"];
    assert_eq!(
        (n.t, n.probe_fails, n.locked_until),
        (240, 2, 90_000 + LONG_LOCK_SECS)
    );
    // A later success clears the count.
    h.traffic(second + LONG_LOCK_SECS * 1000);
    prepare_probe(&mut h);
    let at = h.deadline(h.last_io).unwrap();
    assert_eq!(h.alarm(at), Some(Ping::Probe));
    assert!(h.pong(at + 1));
    assert_eq!((h.nets["mobile"].t, h.nets["mobile"].probe_fails), (360, 0));
}
#[test]
fn lowering_never_shortens_a_week_lock_and_a_moved_wall_clock_cannot_revive_one() {
    let mut h = online("wifi:aa");
    let n = h.nets.get_mut("wifi:aa").unwrap();
    (n.t, n.lock_boot_ms, n.locked_until) = (1800, LONG_LOCK_SECS * 1000, 100 + LONG_LOCK_SECS);
    let mut now = 0;
    for _ in 0..2 {
        now = timeout(&mut h) + 1000;
        h.connected("wifi:aa", now, 200);
    }
    let n = &h.nets["wifi:aa"];
    assert_eq!(n.t, 1350);
    assert_eq!(n.lock_boot_ms, LONG_LOCK_SECS * 1000);
    assert_eq!(
        n.locked_until,
        200 + (LONG_LOCK_SECS * 1000 - now).div_ceil(1000)
    );

    // The boot-time lock ran out, but the wall clock was set back: the stale Unix deadline
    // must not survive the new, shorter lock.
    let mut h = online("wifi:aa");
    let n = h.nets.get_mut("wifi:aa").unwrap();
    (n.t, n.lock_boot_ms, n.locked_until) = (1800, 1000, 9_999_999);
    for _ in 0..2 {
        now = timeout(&mut h) + 1000;
        h.connected("wifi:aa", now, 5000);
    }
    let n = &h.nets["wifi:aa"];
    assert_eq!(
        (n.lock_boot_ms, n.locked_until),
        (now + SHORT_LOCK_SECS * 1000, 5000 + SHORT_LOCK_SECS)
    );
}
#[test]
fn a_late_probe_or_a_late_normal_ping_is_not_evidence() {
    // T 240 s, probe target 360 s, but the alarm only fires at 900 s of silence.
    let mut h = online("mobile");
    prepare_probe(&mut h);
    let due = h.deadline(h.last_io).unwrap();
    assert_eq!(h.alarm(due + 540_000), Some(Ping::Probe));
    h.lost(due + 550_000, true);
    h.connected("mobile", due + 551_000, 100);
    let n = &h.nets["mobile"];
    assert_eq!((n.t, n.probe_fails, n.locked_until), (240, 0, 0));
    // One millisecond inside the margin still counts.
    let mut h = online("mobile");
    prepare_probe(&mut h);
    let due = h.deadline(h.last_io).unwrap();
    assert_eq!(h.alarm(due + 60_000), Some(Ping::Probe));
    h.lost(due + 70_000, true);
    h.connected("mobile", due + 71_000, 100);
    assert_eq!(h.nets["mobile"].probe_fails, 1);
}
#[test]
fn rekey_keeps_a_ping_in_flight_but_learns_nothing_from_it() {
    for answered in [true, false] {
        let mut h = online("wifi");
        h.nets.get_mut("wifi").unwrap().successes = 2;
        let at = backstop(&mut h);
        h.rekey("wifi:aa", at + 2000, 100);
        // Still waiting for P: no new deadline until it comes or times out.
        assert!(h.pending.is_some());
        assert_eq!(h.deadline(at + 2000), None);
        if answered {
            assert!(h.pong(at + 3000));
            assert_eq!(h.deadline(at + 3000), Some(at + 3000 + 240_000));
        } else {
            h.lost(at + 10_001, true);
            h.connected("wifi:aa", at + 11_000, 100);
        }
        assert_eq!(h.nets["wifi"].successes, 2);
        let n = &h.nets["wifi:aa"];
        assert_eq!((n.successes, n.evidence), (0, 0), "answered {answered}");
    }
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
        ("wifi", 1800),
        ("wifi:mac", 1800),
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
#[test]
fn an_interval_learned_under_a_higher_cap_comes_down_on_connect() {
    let learned = Network {
        t: 2537,
        successes: 3,
        ..Network::default()
    };
    let nets = Networks::from([("wifi:aa".to_string(), learned)]);
    let mut h = Heartbeat::new(nets, Limits::default());
    h.connected("wifi:aa", 0, 100);
    assert_eq!(h.nets["wifi:aa"].t, 1800);
    assert_eq!(h.deadline(0), Some(1_800_000));
    // At the cap there is nothing longer to probe.
    assert_eq!(h.alarm(1_800_000), Some(Ping::Backstop));
}
fn timeout(h: &mut Heartbeat) -> u64 {
    let at = backstop(h) + 10_000;
    h.lost(at, true);
    at
}
#[test]
fn two_fast_reconnects_take_a_quarter_off_and_lock_unless_at_floor() {
    for (initial, expected) in [(240, 180), (120, 90), (80, 60), (60, 60), (1779, 1334)] {
        let mut h = online("wifi:aa");
        h.nets.get_mut("wifi:aa").unwrap().t = initial;
        let at = timeout(&mut h);
        h.connected("wifi:aa", at + 15_000, 200);
        assert_eq!(h.nets["wifi:aa"].t, initial);
        let at = timeout(&mut h);
        h.connected("wifi:aa", at + 15_000, 200);
        let n = &h.nets["wifi:aa"];
        let lock = if expected < initial {
            200 + SHORT_LOCK_SECS
        } else {
            0
        };
        assert_eq!((n.t, n.evidence, n.locked_until), (expected, 0, lock));
    }
}
#[test]
fn a_one_off_reset_between_successes_changes_nothing() {
    // A router reboot or a WAN redial: one quick reconnect, then pings at T work again.
    let mut h = online("wifi:aa");
    h.nets.get_mut("wifi:aa").unwrap().t = 1779;
    for _ in 0..30 {
        let at = timeout(&mut h);
        h.connected("wifi:aa", at + 1000, 200);
        let at = backstop(&mut h);
        assert!(h.pong(at + 50));
    }
    let n = &h.nets["wifi:aa"];
    assert_eq!((n.t, n.evidence, n.locked_until), (1779, 0, 0));
}
#[test]
fn failures_on_connections_split_by_other_events_are_not_a_streak() {
    for scenario in 0..4 {
        let mut h = online("wifi:aa");
        h.nets.get_mut("wifi:aa").unwrap().t = 1779;
        let at = timeout(&mut h);
        h.connected("wifi:aa", at + 1000, 200);
        assert_eq!(h.nets["wifi:aa"].evidence, 1);
        let now = at + 2000;
        match scenario {
            // Wi-Fi dropped and came back before the next ping.
            0 => {
                h.lost(now, false);
                h.connected("mobile", now + 10, 200);
                h.connected("wifi:aa", now + 20, 200);
            }
            // The connection broke without a ping, e.g. the server restarted.
            1 => {
                h.lost(now, true);
                h.connected("wifi:aa", now + 10, 200);
            }
            // The daemon restarted.
            2 => {
                h = Heartbeat::new(h.nets.clone(), Limits::default());
                h.connected("wifi:aa", now, 200);
            }
            // Moved off this key while the connection stayed up.
            _ => h.rekey("wifi:bb", now, 200),
        }
        assert_eq!(h.nets["wifi:aa"].evidence, 0, "scenario {scenario}");
        if scenario < 3 {
            let at = timeout(&mut h);
            h.connected("wifi:aa", at + 1000, 200);
            let n = &h.nets["wifi:aa"];
            assert_eq!((n.t, n.evidence), (1779, 1), "scenario {scenario}");
        }
    }
}
#[test]
fn late_alarm_failure_is_not_evidence_against_t() {
    for (late, expected) in [(60_000, 1350), (60_001, 1800)] {
        let mut h = online("wifi:aa");
        h.nets.get_mut("wifi:aa").unwrap().t = 1800;
        let at = timeout(&mut h);
        h.connected("wifi:aa", at + 1000, 200);
        let due = h.deadline(h.last_io).unwrap();
        assert_eq!(h.alarm(due + late), Some(Ping::Backstop));
        h.lost(due + late + 10_000, true);
        h.connected("wifi:aa", due + late + 11_000, 200);
        assert_eq!(h.nets["wifi:aa"].t, expected);
        if late > 60_000 {
            // The late failure also cleared the first piece of evidence.
            assert_eq!(h.nets["wifi:aa"].evidence, 0);
            let at = timeout(&mut h);
            h.connected("wifi:aa", at + 1000, 200);
            assert_eq!(h.nets["wifi:aa"].t, 1800);
        }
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
}
#[test]
fn slow_failed_or_other_network_reconnect_is_not_evidence() {
    for scenario in 0..5 {
        let mut h = online("mobile");
        let at = timeout(&mut h);
        h.connected("mobile", at + 1000, 100);
        assert_eq!(h.nets["mobile"].evidence, 1);
        match scenario {
            0 => {
                let at = timeout(&mut h);
                h.connected("mobile", at + 15_001, 100);
            }
            1 => {
                timeout(&mut h);
                h.connect_failed();
            }
            2 => {
                let at = timeout(&mut h);
                h.connected("wifi", at + 10, 100);
            }
            3 => {
                let at = backstop(&mut h);
                h.pong(at);
            }
            _ => {
                let at = backstop(&mut h);
                h.lost(at + 50, false);
            }
        }
        let n = &h.nets["mobile"];
        assert_eq!(
            (n.t, n.evidence, n.locked_until),
            (240, 0, 0),
            "scenario {scenario}"
        );
    }
}
#[test]
fn upgrade_from_older_rules_drops_their_locks() {
    let mut nets = Networks::from([(
        "wifi:aa".to_string(),
        Network {
            t: 171,
            successes: 3,
            evidence: 1,
            probe_fails: 2,
            locked_until: 9_999_999,
            lock_boot_ms: 9_999_999_000,
        },
    )]);
    let kept = nets.clone();
    upgrade(&mut nets, RULES);
    assert_eq!(nets, kept);
    upgrade(&mut nets, 0);
    let n = &nets["wifi:aa"];
    assert_eq!(
        (
            n.t,
            n.successes,
            n.evidence,
            n.probe_fails,
            n.locked_until,
            n.lock_boot_ms
        ),
        (171, 3, 0, 0, 0, 0)
    );
    // With the lock gone, the stuck interval starts climbing at once.
    let mut h = Heartbeat::new(nets, Limits::default());
    h.connected("wifi:aa", 0, 100);
    assert_eq!(h.deadline(0), Some(291_000));
}

/// Run on one network. The path drops a connection once it has been silent for `idle_timeout`
/// seconds, and the router drops every connection once a day. With `radio`, the radio wakes up
/// every that many milliseconds and pings may piggyback. Returns the number of failed pings and
/// how often T went down.
fn simulate(h: &mut Heartbeat, idle_timeout: u64, days: u64, radio: Option<u64>) -> (u64, u64) {
    const DAY: u64 = 86_400_000;
    let key = h.key.clone();
    let mut now = h.last_io;
    let mut next_reset = now + DAY / 3;
    let mut next_radio = radio.map_or(u64::MAX, |r| now + r);
    let mut last_io = now;
    let (mut failed, mut lowered) = (0, 0);
    while now < days * DAY {
        let due = h.deadline(now).unwrap();
        let t = h.nets[&key].t;
        let ping = if next_radio < due {
            now = next_radio;
            next_radio += radio.unwrap();
            h.radio(now)
        } else {
            now = due;
            h.alarm(now)
        };
        if ping.is_none() {
            continue;
        }
        let reset = next_reset <= now;
        while next_reset <= now {
            next_reset += DAY;
        }
        if reset || now - last_io > idle_timeout * 1000 {
            failed += 1;
            h.lost(now + 10_000, true);
            now += 11_000;
            h.connected(&key, now, 100 + now / 1000);
        } else {
            assert!(h.pong(now + 100));
            now += 100;
        }
        last_io = now;
        while next_radio <= now {
            next_radio += radio.unwrap();
        }
        lowered += u64::from(h.nets[&key].t < t);
    }
    (failed, lowered)
}
#[test]
fn nightly_router_reset_never_lowers_t_and_a_real_timeout_settles_below_it() {
    // No idle timeout to speak of: T climbs to the Wi-Fi cap despite the nightly reset.
    let mut h = online("wifi:aa");
    h.nets.get_mut("wifi:aa").unwrap().t = 1779;
    let (_, lowered) = simulate(&mut h, 1_000_000, 30, None);
    assert_eq!((h.nets["wifi:aa"].t, lowered), (1800, 0));

    // The home Wi-Fi seen in the field: about 32 minutes, starting from where 0.16.2 left T.
    // The cap stays under the timeout, so only the nightly resets ever fail a ping.
    let mut h = online("wifi:aa");
    h.nets.get_mut("wifi:aa").unwrap().t = 171;
    let (failed, lowered) = simulate(&mut h, 1920, 30, None);
    assert_eq!((h.nets["wifi:aa"].t, lowered), (1800, 0));
    assert!(failed <= 30, "failed = {failed}");

    // A timeout under the cap has to be found by probing.
    let mut h = online("wifi:aa");
    h.nets.get_mut("wifi:aa").unwrap().t = 171;
    let (failed, lowered) = simulate(&mut h, 1500, 30, None);
    let t = h.nets["wifi:aa"].t;
    assert!((1000..1500).contains(&t), "t = {t}");
    assert_eq!(lowered, 0);
    // 30 nightly resets, plus the probe past the timeout: once, again a day later, then weekly.
    assert!(failed <= 30 + 7, "failed = {failed}");

    // The timeout shrinks under a learned T: two failures in a row bring T below it once.
    let mut h = online("wifi:aa");
    h.nets.get_mut("wifi:aa").unwrap().t = 1779;
    let (_, lowered) = simulate(&mut h, 1500, 30, None);
    let t = h.nets["wifi:aa"].t;
    assert!((1000..1500).contains(&t), "t = {t}");
    assert_eq!(lowered, 1);
}
#[test]
fn piggybacks_between_failures_cannot_hide_a_real_timeout() {
    // The radio wakes every 23 minutes, so pings mostly piggyback before T. The nightly reset
    // still never lowers T, and a 1500 s timeout under T = 1800 still brings T below it.
    for (timeout, start) in [(1_000_000, 1779), (1500, 171), (1500, 1800)] {
        let mut h = online("wifi:aa");
        h.nets.get_mut("wifi:aa").unwrap().t = start;
        let (failed, lowered) = simulate(&mut h, timeout, 30, Some(1_380_000));
        let t = h.nets["wifi:aa"].t;
        match (timeout, start) {
            (1500, 1800) => assert!(t < 1500 && lowered >= 1, "t = {t}"),
            (1500, _) => assert!((1000..1500).contains(&t) && lowered == 0, "t = {t}"),
            _ => assert_eq!((t, lowered), (1800, 0)),
        }
        assert!(failed <= 30 + 10, "timeout {timeout}: failed = {failed}");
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
    // State written by 0.16.2, which had neither counter, still loads.
    let mut old: serde_json::Value = serde_json::from_slice(&saved).unwrap();
    let entry = old["mobile"].as_object_mut().unwrap();
    entry.remove("evidence");
    entry.remove("probe_fails");
    let mut nets: Networks = serde_json::from_value(old).unwrap();
    nets.get_mut("mobile").unwrap().probe_fails = 1;
    assert_eq!(nets, h.nets);
    restore_locks(&mut nets, true, at + 10_000, 999_999);
    assert_eq!(
        nets["mobile"].lock_boot_ms,
        at + 10_000 + SHORT_LOCK_SECS * 1000
    );
    // A clock far behind the saved deadline cannot stretch a lock past the longest one.
    let mut skewed = nets.clone();
    skewed.get_mut("mobile").unwrap().locked_until = u64::MAX / 4000;
    restore_locks(&mut skewed, false, 1000, 0);
    assert_eq!(skewed["mobile"].lock_boot_ms, 1000 + LONG_LOCK_SECS * 1000);
    // The bound is written back, so the next boot cannot extend it again.
    assert_eq!(skewed["mobile"].locked_until, LONG_LOCK_SECS);
    restore_locks(&mut nets, false, 1000, 1000 + SHORT_LOCK_SECS - 3);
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

mod clock;
mod conn;
mod control;
mod delivery;
mod diagnostics;
mod fcm;
mod freeze;
mod gms;
mod heartbeat;
mod icons;
mod injector;
mod log;
mod netmon;
mod notifier;
mod protocol;
mod state;
#[cfg(test)]
mod tests;
mod tls;
mod uevent;
mod wakelock;
mod wakeup_thread;
use std::{
    fs::{self, OpenOptions},
    io,
    os::fd::AsRawFd,
    path::Path,
    rc::Rc,
};
use tokio::{
    signal::unix::{signal, SignalKind},
    sync::broadcast,
};

async fn run(
    dir: &Path,
    path: &Path,
    config: state::Config,
    prior: &mut Option<state::Stats>,
) -> io::Result<Option<state::Config>> {
    let mut term = signal(SignalKind::terminate())?;
    let mut int = signal(SignalKind::interrupt())?;
    let mut hup = signal(SignalKind::hangup())?;
    let config = Rc::new(config);
    let log = log::Log::new(dir, &config.log_level)?;
    if let Err(e) = fs::write("/proc/self/oom_score_adj", "-1000") {
        log.write("warn", &format!("oom_score_adj: {e}"));
    }
    let store = Rc::new(state::Store::open(dir, clock::boot())?);
    let alarm = clock::Alarm::open()?;
    if alarm.name == "boottime" {
        log.write(
            "warn",
            "BOOTTIME_ALARM unavailable; deadlines resume after system wake",
        );
    }
    let monitor = wakeup_thread::Handoff::start(alarm.raw())?;
    let stats = prior
        .get_or_insert_with(|| {
            state::Status::new(
                config.server.clone(),
                alarm.name,
                store.saved.borrow().nets.clone(),
            )
        })
        .clone();
    {
        let mut s = stats.borrow_mut();
        s.apply_config(&config);
        s.auth_failed = false;
        s.connected = false;
        s.net_type = None;
        s.connected_since = None;
        s.iface.clear();
        s.net_key.clear();
        s.t_current = None;
        s.uevent_active = false;
        s.alarm_clock = alarm.name;
    }
    let locks = wakelock::Locks::new(wakelock::SysPower, log.clone());
    let listener = control::bind()?;
    let (events, rx) = broadcast::channel(32);
    let routes = netmon::subscribe()?;
    let uevents = uevent::open(&log);
    match uevents {
        Ok(sock) => {
            stats.borrow_mut().uevent_active = true;
            let (tx, st, logger) = (events.clone(), stats.clone(), log.clone());
            tokio::task::spawn_local(async move {
                if let Err(e) = uevent::listen(sock, tx, &st).await {
                    st.borrow_mut().uevent_active = false;
                    state::report(&st, &logger, &format!("uevent: {e}"));
                }
            });
        }
        Err(e) => state::report(&stats, &log, &format!("uevent unavailable: {e}")),
    }
    let post = notifier::Notifier::start(
        &config.module_dir,
        alarm.clone(),
        locks.clone(),
        stats.clone(),
        log.clone(),
    )?;
    let delivery = Rc::new(delivery::Delivery {
        icons: icons::Icons::open(dir.join("icons"))?,
        allow: config.allow_packages.clone(),
        post,
        inject: injector::Injector::new(&config.module_dir, locks.clone(), log.clone())?,
        clock: alarm.clone(),
        locks: locks.clone(),
        log: log.clone(),
        link: Default::default(),
    });
    let bridge = fcm::Bridge::new();
    let gms_state = Rc::new(gms::State::default());
    // Unverified until the first evaluation has checked the kernel.
    gms_state.dirty.set(true);
    let gms_events = events.subscribe();
    let engine = conn::Engine {
        config,
        clock: alarm.clone(),
        locks: locks.clone(),
        monitor: monitor.clone(),
        routes: Rc::new(netmon::Routes),
        events: rx,
        delivery: delivery.clone(),
        store,
        stats: stats.clone(),
        log: log.clone(),
        bridge: bridge.clone(),
    };
    let control = control::Ctx {
        stats: stats.clone(),
        delivery,
        bridge: bridge.clone(),
        store: engine.store.clone(),
        gms: gms_state.clone(),
    };
    let blocker = gms::run(
        gms_state,
        bridge.clone(),
        engine.store.clone(),
        alarm.clone(),
        locks.clone(),
        gms_events,
        log.clone(),
    );
    let services = async {
        tokio::select! {
            r=alarm.drive()=>r,r=engine.run()=>r,r=netmon::listen(routes,events)=>r,
            r=control::serve(listener,control)=>r,r=blocker=>r
        }
    };
    let out = {
        let services = monitor.drive(&locks, services);
        tokio::pin!(services);
        loop {
            tokio::select! {
                _=term.recv()=>break Ok(None),_=int.recv()=>break Ok(None),
                r=&mut services=>break r.map(|_|None),
                _=hup.recv()=>match state::Config::read(path){
                    Ok(new)=>{log.write("info","reloading configuration");break Ok(Some(new));}
                    Err(e)=>state::report(&stats,&log,&format!("configuration reload: {e}"))
                }
            }
        }
        // `services` drops here, killing any iptables call still in flight, so
        // it cannot re-add a rule after the cleanup below.
    };
    // Nothing relays for GMS once this run ends: give it its connection back.
    match gms::clear_sync() {
        Ok(0) => {}
        Ok(_) => log.write("info", "gms: unblocked (stopping)"),
        Err(e) => log.write("warn", &format!("gms: unblock failed on exit: {e}")),
    }
    out
}
fn entry() -> io::Result<bool> {
    let args: Vec<_> = std::env::args().skip(1).collect();
    let path = match args.as_slice() {
        [cmd] if cmd == "run" => "/data/adb/xpush/config.toml",
        [cmd, opt, path] if cmd == "run" && opt == "--config" => path,
        [cmd] if cmd == "status" => return control::client("status"),
        [cmd]
            if matches!(
                cmd.as_str(),
                "fcm_status"
                    | "fcm_enable"
                    | "fcm_disable"
                    | "fcm_refresh"
                    | "fcm_resume"
                    | "gms_block_on"
                    | "gms_block_off"
            ) =>
        {
            return control::client(cmd)
        }
        // Run by the supervisor after the daemon exited, however it died.
        [cmd] if cmd == "gms_clear" => {
            let lock = OpenOptions::new()
                .create(true)
                .truncate(false)
                .write(true)
                .open("/data/adb/xpush/xpushd.lock")?;
            if unsafe { libc::flock(lock.as_raw_fd(), libc::LOCK_EX | libc::LOCK_NB) } != 0 {
                return Err(io::Error::other("xpushd is running"));
            }
            let removed = gms::clear_sync()?;
            println!("{{\"ok\":true,\"removed\":{removed}}}");
            return Ok(true);
        }
        [cmd, m] if cmd == "notify" => {
            let value: serde_json::Value = serde_json::from_str(m)?;
            return control::client(&format!("notify {value}"));
        }
        [cmd, host, port, netid @ ..] if cmd == "--resolve" && netid.len() <= 1 => {
            let netid = match netid.first() {
                Some(n) => Some(n.parse().map_err(io::Error::other)?),
                None => None,
            };
            conn::resolver(host, port.parse().map_err(io::Error::other)?, netid)?;
            return Ok(true);
        }
        _ => {
            return Err(io::Error::other(
                "usage: xpushd run [--config PATH] | status | notify JSON",
            ))
        }
    };
    unsafe {
        libc::umask(0o077);
    }
    let dir = Path::new("/data/adb/xpush");
    fs::create_dir_all(dir)?;
    let lock = OpenOptions::new()
        .create(true)
        .truncate(false)
        .write(true)
        .open(dir.join("xpushd.lock"))?;
    clock::checked(unsafe { libc::flock(lock.as_raw_fd(), libc::LOCK_EX | libc::LOCK_NB) })?;
    // A block left by a daemon that was killed would cut GMS off while nothing
    // relays for it. Before the configuration is read: a bad one must not keep
    // it in place.
    let _ = gms::clear_sync();
    let path = Path::new(path);
    let mut config = state::Config::read(path)?;
    let mut stats = None;
    let runtime = tokio::runtime::Builder::new_current_thread()
        .enable_io()
        .enable_time()
        .build()?;
    while let Some(new) =
        tokio::task::LocalSet::new().block_on(&runtime, run(dir, path, config, &mut stats))?
    {
        config = new;
    }
    Ok(true)
}
fn main() {
    match entry() {
        Ok(true) => {}
        Ok(false) => std::process::exit(1),
        Err(e) => {
            eprintln!("xpushd: {e}");
            std::process::exit(1);
        }
    }
}

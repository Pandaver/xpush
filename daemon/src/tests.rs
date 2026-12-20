use super::*;
use base64::{engine::general_purpose::STANDARD, Engine as _};
use clock::{Deadlines, LocalFuture};
use futures_util::{SinkExt, StreamExt};
use serde_json::{json, Value};
use sha2::{Digest, Sha256};
use std::{
    cell::{Cell, RefCell},
    collections::{BTreeMap, VecDeque},
    fs, io,
    net::{IpAddr, SocketAddr},
    os::fd::RawFd,
    path::{Path, PathBuf},
    rc::Rc,
    sync::atomic::{AtomicUsize, Ordering},
    time::Duration,
};
use tokio::{
    net::{TcpListener, TcpStream},
    sync::{broadcast, watch},
    time::timeout,
};
use tokio_tungstenite::{
    accept_hdr_async,
    tungstenite::{
        handshake::server::{Request, Response},
        Message,
    },
    WebSocketStream,
};

pub(super) struct Temp(pub(super) PathBuf);
impl Temp {
    pub(super) fn new() -> Self {
        static N: AtomicUsize = AtomicUsize::new(0);
        let dir = std::env::temp_dir().join(format!(
            "xpushd-test-{}-{}",
            std::process::id(),
            N.fetch_add(1, Ordering::Relaxed)
        ));
        fs::create_dir(&dir).unwrap();
        Self(dir)
    }
}
impl Drop for Temp {
    fn drop(&mut self) {
        let _ = fs::remove_dir_all(&self.0);
    }
}
pub(super) struct Manual(watch::Sender<u64>);
impl Manual {
    pub(super) fn new() -> Rc<Self> {
        Rc::new(Self(watch::channel(0).0))
    }
    pub(super) fn set(&self, ms: u64) {
        self.0.send_replace(ms);
    }
}
impl Deadlines for Manual {
    fn now(&self) -> u64 {
        *self.0.borrow()
    }
    fn until(&self, when: u64) -> LocalFuture<'_, ()> {
        Box::pin(async move {
            let mut rx = self.0.subscribe();
            rx.wait_for(|v| *v >= when).await.unwrap();
        })
    }
}
#[derive(Default)]
pub(super) struct FakePower {
    on: Cell<usize>,
    off: Cell<usize>,
}
impl wakelock::Power for Rc<FakePower> {
    fn hold(&self) -> io::Result<()> {
        self.on.set(self.on.get() + 1);
        Ok(())
    }
    fn release(&self) -> io::Result<()> {
        self.off.set(self.off.get() + 1);
        Ok(())
    }
}
pub(super) struct FakeNet;
impl netmon::Identify for FakeNet {
    fn identify(&self, _: IpAddr) -> LocalFuture<'_, io::Result<Option<netmon::NetworkInfo>>> {
        Box::pin(async {
            Ok(Some(netmon::NetworkInfo {
                key: "mobile".into(),
                iface: "rmnet0".into(),
                index: 5,
                labels: BTreeMap::from([(115, 5), (118, 4)]),
            }))
        })
    }
    fn route(
        &self,
        targets: Vec<SocketAddr>,
        _: netmon::Path,
    ) -> LocalFuture<'_, io::Result<Option<netmon::NetworkInfo>>> {
        self.identify(targets[0].ip())
    }
    fn netid(&self) -> Option<u32> {
        None
    }
    fn prepare(&self, _: RawFd, _: netmon::Path) -> io::Result<()> {
        Ok(())
    }
}
/// Reports the connection on `current` while new connections would take `default`, or reach
/// nothing when `reachable` is false.
struct SwitchNet {
    current: Cell<u32>,
    default: Cell<u32>,
    reachable: Cell<bool>,
    probes: Cell<usize>,
}
fn network(index: u32) -> netmon::NetworkInfo {
    let (key, iface) = if index == 24 {
        ("wifi:aa", "wlan0")
    } else {
        ("mobile", "rmnet_data2")
    };
    netmon::NetworkInfo {
        key: key.into(),
        iface: iface.into(),
        index,
        labels: BTreeMap::new(),
    }
}
impl netmon::Identify for SwitchNet {
    fn identify(&self, _: IpAddr) -> LocalFuture<'_, io::Result<Option<netmon::NetworkInfo>>> {
        let n = network(self.current.get());
        Box::pin(async move { Ok(Some(n)) })
    }
    fn route(
        &self,
        _: Vec<SocketAddr>,
        _: netmon::Path,
    ) -> LocalFuture<'_, io::Result<Option<netmon::NetworkInfo>>> {
        self.probes.set(self.probes.get() + 1);
        let n = self.reachable.get().then(|| network(self.default.get()));
        Box::pin(async move { Ok(n) })
    }
    fn netid(&self) -> Option<u32> {
        None
    }
    fn prepare(&self, _: RawFd, _: netmon::Path) -> io::Result<()> {
        Ok(())
    }
}
/// Android routes the server through a VPN when `vpn` is set, keeping the physical netId as an
/// app-proof VPN does; direct connections fail unless `direct` is set.
struct VpnNet {
    vpn: Cell<bool>,
    direct: Cell<bool>,
    prepared: RefCell<Vec<netmon::Path>>,
}
impl netmon::Identify for VpnNet {
    fn identify(&self, addr: IpAddr) -> LocalFuture<'_, io::Result<Option<netmon::NetworkInfo>>> {
        FakeNet.identify(addr)
    }
    fn route(
        &self,
        targets: Vec<SocketAddr>,
        path: netmon::Path,
    ) -> LocalFuture<'_, io::Result<Option<netmon::NetworkInfo>>> {
        if self.vpn.get() && path == netmon::Path::System {
            let tun = netmon::NetworkInfo {
                key: "tun0".into(),
                iface: "tun0".into(),
                index: 30,
                labels: BTreeMap::new(),
            };
            return Box::pin(async move { Ok(Some(tun)) });
        }
        FakeNet.route(targets, path)
    }
    fn netid(&self) -> Option<u32> {
        Some(100)
    }
    fn prepare(&self, _: RawFd, path: netmon::Path) -> io::Result<()> {
        self.prepared.borrow_mut().push(path);
        if path == netmon::Path::Direct && !self.direct.get() {
            return Err(io::Error::from_raw_os_error(libc::ENETUNREACH));
        }
        Ok(())
    }
}
impl wakeup_thread::Monitor for FakeNet {
    fn watch(&self, _: RawFd) -> io::Result<()> {
        Ok(())
    }
}
#[derive(Default)]
struct FakePost {
    calls: RefCell<Vec<Value>>,
    results: RefCell<VecDeque<Result<(), String>>>,
}
impl notifier::Post for FakePost {
    fn post(&self, r: Value) -> LocalFuture<'_, Result<(), String>> {
        Box::pin(async move {
            self.calls.borrow_mut().push(r);
            self.results.borrow_mut().pop_front().unwrap_or(Ok(()))
        })
    }
}
#[derive(Default)]
struct FakeInject {
    calls: RefCell<Vec<Value>>,
    results: RefCell<VecDeque<Result<(), String>>>,
}
impl injector::Inject for FakeInject {
    fn inject(&self, r: Value) -> LocalFuture<'_, Result<(), String>> {
        Box::pin(async move {
            self.calls.borrow_mut().push(r);
            self.results.borrow_mut().pop_front().unwrap_or(Ok(()))
        })
    }
}
fn delivery(dir: &Path, clock: Rc<Manual>, post: Rc<FakePost>) -> Rc<delivery::Delivery> {
    let log = log::Log::new(dir, "debug").unwrap();
    Rc::new(delivery::Delivery {
        icons: icons::Icons::open(dir.join("icons")).unwrap(),
        allow: vec!["test.app".into()],
        post,
        inject: Rc::new(FakeInject::default()),
        clock,
        locks: wakelock::Locks::new(Rc::new(FakePower::default()), log.clone()),
        log,
        link: Default::default(),
    })
}
pub(super) async fn observed(mut condition: impl FnMut() -> bool) {
    timeout(Duration::from_secs(3), async {
        while !condition() {
            tokio::task::yield_now().await;
        }
    })
    .await
    .expect("condition not observed");
}
type Peer = WebSocketStream<TcpStream>;
async fn accept(server: &TcpListener, token: &str) -> Peer {
    let (sock, _) = server.accept().await.unwrap();
    accept_hdr_async(sock, |req: &Request, res: Response| {
        assert_eq!(req.uri().path(), "/ws");
        assert_eq!(req.headers()["authorization"], format!("Bearer {token}"));
        Ok(res)
    })
    .await
    .unwrap()
}
async fn recv(peer: &mut Peer) -> Value {
    let frame = timeout(Duration::from_secs(3), peer.next())
        .await
        .expect("missing WS frame")
        .unwrap()
        .unwrap();
    serde_json::from_str(frame.to_text().unwrap()).unwrap()
}
async fn send(peer: &mut Peer, v: Value) {
    peer.send(Message::text(v.to_string())).await.unwrap();
}
fn message(seq: u64, payload: Value) -> Value {
    json!({"t":"msg","seq":seq,"ts":12345,"m":payload})
}
#[tokio::test(flavor = "current_thread")]
async fn a_close_while_waiting_for_p_is_not_evidence_but_a_dead_transport_is() {
    tokio::task::LocalSet::new()
        .run_until(timeout(Duration::from_secs(30), close_or_reset_scenario()))
        .await
        .unwrap();
}
async fn close_or_reset_scenario() {
    let dir = Temp::new();
    let server = TcpListener::bind("127.0.0.1:0").await.unwrap();
    let token = std::process::id().to_string();
    let clock = Manual::new();
    let delivery = delivery(&dir.0, clock.clone(), Rc::new(FakePost::default()));
    let st = Rc::new(state::Store::open(&dir.0, 0).unwrap());
    let config = Rc::new(state::Config {
        server: format!("ws://{}/ws", server.local_addr().unwrap()),
        token: token.clone(),
        ..Default::default()
    });
    let stats = state::Status::new(config.server.clone(), "boottime", Default::default());
    let (_events, rx) = broadcast::channel(32);
    let engine = conn::Engine {
        config,
        clock: clock.clone(),
        locks: delivery.locks.clone(),
        monitor: Rc::new(FakeNet),
        routes: Rc::new(FakeNet),
        events: rx,
        delivery: delivery.clone(),
        store: st.clone(),
        stats: stats.clone(),
        log: delivery.log.clone(),
        bridge: fcm::Bridge::new(),
    };
    let _task = tokio::task::spawn_local(engine.run());
    let mut peer = accept(&server, &token).await;
    recv(&mut peer).await;
    send(&mut peer, json!({"t":"hello_ok","epoch":"e"})).await;
    observed(|| stats.borrow().connected).await;
    // The server closes the WebSocket while the ping waits for P.
    clock.set(240_000);
    assert_eq!(recv(&mut peer).await, json!({"t":"p"}));
    peer.close(None).await.unwrap();
    observed(|| !stats.borrow().connected).await;
    let mut peer = accept(&server, &token).await;
    recv(&mut peer).await;
    send(&mut peer, json!({"t":"hello_ok","epoch":"e"})).await;
    observed(|| stats.borrow().connected).await;
    assert_eq!(stats.borrow().nets["mobile"].evidence, 0);
    // The transport dies under the ping instead, and the reconnect is quick.
    clock.set(480_000);
    assert_eq!(recv(&mut peer).await, json!({"t":"p"}));
    drop(peer);
    observed(|| !stats.borrow().connected).await;
    let mut peer = accept(&server, &token).await;
    recv(&mut peer).await;
    send(&mut peer, json!({"t":"hello_ok","epoch":"e"})).await;
    observed(|| stats.borrow().nets["mobile"].evidence == 1).await;
    assert_eq!(st.saved.borrow().nets["mobile"].evidence, 1);
}
#[test]
fn state_from_older_heartbeat_rules_loses_its_locks_on_open() {
    let dir = Temp::new();
    let until = clock::wall() + 600_000;
    // What 0.16.2 wrote: no rules revision, no counters.
    let old = json!({"epoch":"e","ack":7,"boot_id":"previous-boot",
        "nets":{"wifi:aa":{"t":171,"successes":3,"locked_until":until,"lock_boot_ms":5}}});
    let path = dir.0.join("state.json");
    fs::write(&path, old.to_string()).unwrap();
    let store = state::Store::open(&dir.0, 1000).unwrap();
    let disk: state::Saved = serde_json::from_slice(&fs::read(&path).unwrap()).unwrap();
    assert_eq!(disk.heartbeat_rules, heartbeat::RULES);
    assert_eq!(disk.ack, 7);
    let n = &disk.nets["wifi:aa"];
    assert_eq!(
        (n.t, n.successes, n.locked_until, n.lock_boot_ms),
        (171, 3, 0, 0)
    );
    assert_eq!(disk.nets, store.saved.borrow().nets);
    // A fresh install starts on the current rules.
    let fresh = Temp::new();
    let store = state::Store::open(&fresh.0, 0).unwrap();
    assert_eq!(store.saved.borrow().heartbeat_rules, heartbeat::RULES);
}
#[tokio::test(flavor = "current_thread")]
async fn websocket_epoch_replay_icons_pong_retry_and_auth_stop() {
    tokio::task::LocalSet::new()
        .run_until(timeout(Duration::from_secs(30), replay_scenario()))
        .await
        .unwrap();
}
async fn replay_scenario() {
    let dir = Temp::new();
    let server = TcpListener::bind("127.0.0.1:0").await.unwrap();
    let token = std::process::id().to_string();
    let clock = Manual::new();
    let post = Rc::new(FakePost::default());
    let delivery = delivery(&dir.0, clock.clone(), post.clone());
    let st = Rc::new(state::Store::open(&dir.0, 0).unwrap());
    st.update(|s| {
        s.epoch = "old".into();
        s.ack = 99;
    })
    .unwrap();
    let config = Rc::new(state::Config {
        server: format!("ws://{}/ws", server.local_addr().unwrap()),
        token: token.clone(),
        ..Default::default()
    });
    let stats = state::Status::new(config.server.clone(), "boottime", Default::default());
    // Use values absent from the host so a fresh probe on either hello fails the assertion.
    let adb = Temp::new();
    fs::create_dir(adb.0.join("ksu")).unwrap();
    {
        let mut status = stats.borrow_mut();
        status.root = diagnostics::Root::detect(&adb.0);
        status.device.parse_properties(
            "[ro.product.brand]: [Xiaomi]\n[ro.product.model]: [23127PN0CC]\n\
             [ro.build.version.release]: [16]\n[ro.build.version.sdk]: [36]",
        );
    }
    drop(adb);
    let client = json!({"version":env!("CARGO_PKG_VERSION"), "brand":"Xiaomi",
        "model":"23127PN0CC", "android":"16", "sdk":36, "root":"kernelsu"});
    let (events, rx) = broadcast::channel(32);
    let engine = conn::Engine {
        config,
        clock: clock.clone(),
        locks: delivery.locks.clone(),
        monitor: Rc::new(FakeNet),
        routes: Rc::new(FakeNet),
        events: rx,
        delivery: delivery.clone(),
        store: st.clone(),
        stats: stats.clone(),
        log: delivery.log.clone(),
        bridge: fcm::Bridge::new(),
    };
    let task = tokio::task::spawn_local(engine.run());
    let mut peer = accept(&server, &token).await;
    assert_eq!(
        recv(&mut peer).await,
        json!({"t":"hello","v":1,"epoch":"old","ack":99,"client":client,"caps":["fcm"]})
    );
    send(&mut peer, json!({"t":"hello_ok","epoch":"new"})).await;
    observed(|| stats.borrow().connected).await;
    assert_eq!(st.saved.borrow().ack, 0);
    let icon = b"icon fixture";
    let sha = format!("{:x}", Sha256::digest(icon));
    let m =
        json!({"op":"post","to":"test.app","title":"hello","icon_sha":sha,"small_icon_sha":sha});
    let mut future = message(1, m.clone());
    future["ts"] = json!(i64::MAX);
    send(&mut peer, future).await;
    send(&mut peer, message(1, m.clone())).await;
    send(
        &mut peer,
        message(
            3,
            json!({"op":"cancel","to":"denied.app","collapse_id":"a"}),
        ),
    )
    .await;
    assert_eq!(recv(&mut peer).await, json!({"t":"icon","sha":sha}));
    send(
        &mut peer,
        json!({"t":"icon","sha":sha,"png":STANDARD.encode(icon)}),
    )
    .await;
    for ack in [
        json!({"t":"ack","seq":1}),
        json!({"t":"ack","seq":1}),
        json!({"t":"ack","seq":3,"err":"not_allowed"}),
    ] {
        assert_eq!(recv(&mut peer).await, ack);
    }
    assert_eq!(post.calls.borrow().len(), 1);
    assert_eq!(stats.borrow().recent.len(), 2);
    assert_eq!(stats.borrow().recent[1].latency_ms, 0);
    assert_eq!(stats.borrow().recent[0].err.as_deref(), Some("not_allowed"));
    assert_eq!(stats.borrow().net_type, Some("mobile"));
    let request = post.calls.borrow()[0].clone();
    assert_eq!(
        fs::read(request["icon_path"].as_str().unwrap()).unwrap(),
        icon
    );
    assert_eq!(request["icon_path"], request["small_icon_path"]);
    clock.set(180_000);
    events.send(netmon::Event::Radio(Some(118))).unwrap();
    events.send(netmon::Event::Radio(Some(115))).unwrap();
    assert_eq!(recv(&mut peer).await, json!({"t":"p"}));
    assert_eq!(stats.borrow().radio.matched, 1);
    send(&mut peer, json!({"t":"P"})).await;
    // An acknowledged message orders the P before the next virtual clock jump.
    post.results
        .borrow_mut()
        .push_back(Err("channel_disabled".into()));
    send(&mut peer, message(4, m.clone())).await;
    assert_eq!(
        recv(&mut peer).await,
        json!({"t":"ack","seq":4,"err":"channel_disabled"})
    );
    clock.set(420_000);
    assert_eq!(recv(&mut peer).await, json!({"t":"p"}));
    send(&mut peer, json!({"t":"P"})).await;
    observed(|| stats.borrow().nets["mobile"].successes == 2).await;
    clock.set(600_000);
    events.send(netmon::Event::Radio(Some(115))).unwrap();
    assert_eq!(recv(&mut peer).await, json!({"t":"p"}));
    send(&mut peer, json!({"t":"P"})).await;
    observed(|| stats.borrow().nets["mobile"].successes == 3).await;
    clock.set(840_000);
    events.send(netmon::Event::Radio(Some(115))).unwrap();
    assert!(timeout(Duration::from_millis(20), peer.next())
        .await
        .is_err());
    clock.set(960_000);
    events.send(netmon::Event::Radio(Some(115))).unwrap();
    assert_eq!(recv(&mut peer).await, json!({"t":"p"}));
    send(&mut peer, json!({"t":"P"})).await;
    observed(|| stats.borrow().nets["mobile"].t == 360).await;
    drop(peer);
    observed(|| !stats.borrow().connected).await;
    assert_eq!(stats.borrow().net_type, None);
    clock.set(964_999);
    assert!(timeout(Duration::from_millis(20), server.accept())
        .await
        .is_err());
    clock.set(965_000);
    let mut peer = accept(&server, &token).await;
    assert_eq!(
        recv(&mut peer).await,
        json!({"t":"hello","v":1,"epoch":"new","ack":4,"client":client,"caps":["fcm"]})
    );
    send(&mut peer, json!({"t":"hello_ok","epoch":"new"})).await;
    send(&mut peer, message(4, m)).await;
    assert_eq!(recv(&mut peer).await, json!({"t":"ack","seq":4}));
    assert_eq!(post.calls.borrow().len(), 2);
    let missing = "0".repeat(64);
    send(
        &mut peer,
        message(5, json!({"to":"test.app","icon_sha":missing})),
    )
    .await;
    assert_eq!(recv(&mut peer).await, json!({"t":"icon","sha":missing}));
    let ack = timeout(Duration::from_secs(8), peer.next())
        .await
        .unwrap()
        .unwrap()
        .unwrap();
    assert_eq!(
        serde_json::from_str::<Value>(ack.to_text().unwrap()).unwrap(),
        json!({"t":"ack","seq":5})
    );
    assert!(post
        .calls
        .borrow()
        .last()
        .unwrap()
        .get("icon_path")
        .is_none());
    clock.set(1_325_000);
    assert_eq!(recv(&mut peer).await, json!({"t":"p"}));
    // Withhold P. A new TCP connection must arrive without advancing the backoff clock.
    let (mut rejected, _) = server.accept().await.unwrap();
    assert_eq!(stats.borrow().pong_timeouts, 1);
    drop(peer);
    use tokio::io::{AsyncReadExt, AsyncWriteExt};
    let mut request = [0u8; 2048];
    assert!(rejected.read(&mut request).await.unwrap() > 0);
    rejected
        .write_all(b"HTTP/1.1 401 Unauthorized\r\nContent-Length: 0\r\n\r\n")
        .await
        .unwrap();
    drop(rejected);
    observed(|| stats.borrow().auth_failed).await;
    clock.set(999_999_999);
    events.send(netmon::Event::Change).unwrap();
    assert!(timeout(Duration::from_millis(20), server.accept())
        .await
        .is_err());
    let s = stats.borrow();
    assert_eq!(
        (
            s.ping_piggyback,
            s.ping_backstop,
            s.ping_probe,
            s.reconnects,
            s.msgs_received
        ),
        (2, 2, 1, 2, 6)
    );
    assert_eq!(s.msgs_failed["not_allowed"], 1);
    assert_eq!(
        state::Store::open(&dir.0, clock.now())
            .unwrap()
            .saved
            .borrow()
            .ack,
        5
    );
    task.abort();
}
#[tokio::test(flavor = "current_thread")]
async fn connection_follows_the_default_network_once_it_settles() {
    tokio::task::LocalSet::new()
        .run_until(timeout(Duration::from_secs(20), switch_scenario()))
        .await
        .unwrap();
}
async fn no_connection(server: &TcpListener, ms: u64) {
    assert!(timeout(Duration::from_millis(ms), server.accept())
        .await
        .is_err());
}
async fn switch_scenario() {
    let dir = Temp::new();
    let server = TcpListener::bind("127.0.0.1:0").await.unwrap();
    let token = "switch".to_string();
    let clock = Manual::new();
    let delivery = delivery(&dir.0, clock.clone(), Rc::new(FakePost::default()));
    let config = Rc::new(state::Config {
        server: format!("ws://{}/ws", server.local_addr().unwrap()),
        token: token.clone(),
        ..Default::default()
    });
    let stats = state::Status::new(config.server.clone(), "boottime", Default::default());
    let net = Rc::new(SwitchNet {
        current: Cell::new(19),
        default: Cell::new(19),
        reachable: Cell::new(true),
        probes: Cell::new(0),
    });
    let (events, rx) = broadcast::channel(32);
    let engine = conn::Engine {
        config,
        clock: clock.clone(),
        locks: delivery.locks.clone(),
        monitor: Rc::new(FakeNet),
        routes: net.clone(),
        events: rx,
        delivery: delivery.clone(),
        store: Rc::new(state::Store::open(&dir.0, 0).unwrap()),
        stats: stats.clone(),
        log: delivery.log.clone(),
        bridge: fcm::Bridge::new(),
    };
    let task = tokio::task::spawn_local(engine.run());
    let mut first = accept(&server, &token).await;
    recv(&mut first).await;
    send(&mut first, json!({"t":"hello_ok","epoch":"e"})).await;
    observed(|| stats.borrow().connected).await;
    clock.set(10_000);
    // A change that keeps the default network leaves the connection alone.
    events.send(netmon::Event::Rules).unwrap();
    no_connection(&server, 300).await;

    // Wi-Fi becomes the default while cellular stays up, but flaps back within the settle time.
    net.default.set(24);
    events.send(netmon::Event::Change).unwrap();
    tokio::time::sleep(Duration::from_millis(100)).await;
    net.default.set(19);
    events.send(netmon::Event::Change).unwrap();
    tokio::time::sleep(Duration::from_millis(100)).await;
    net.default.set(24);
    events.send(netmon::Event::Change).unwrap();
    let settled = std::time::Instant::now();
    // The first deadline has passed; only the last change counts.
    no_connection(&server, 120).await;
    let mut second = accept(&server, &token).await;
    assert!(settled.elapsed() >= Duration::from_millis(190));
    recv(&mut second).await;
    net.current.set(24);
    send(&mut second, json!({"t":"hello_ok","epoch":"e"})).await;
    observed(|| stats.borrow().connected && stats.borrow().net_key == "wifi:aa").await;

    // A due move waits for the outstanding ping instead of charging it to Wi-Fi.
    clock.set(250_000);
    assert_eq!(recv(&mut second).await, json!({"t":"p"}));
    net.default.set(19);
    events.send(netmon::Event::Change).unwrap();
    let before = net.probes.get();
    no_connection(&server, 500).await;
    // Waiting costs no lookups.
    assert!(net.probes.get() - before <= 1);
    send(&mut second, json!({"t":"P"})).await;
    let mut third = accept(&server, &token).await;
    recv(&mut third).await;
    send(&mut third, json!({"t":"hello_ok","epoch":"e"})).await;
    observed(|| stats.borrow().connected && stats.borrow().reconnects == 2).await;

    // The default network cannot reach this literal address: keep the working connection.
    net.reachable.set(false);
    events.send(netmon::Event::Change).unwrap();
    no_connection(&server, 500).await;

    let s = stats.borrow();
    assert_eq!((s.reconnects, s.pong_timeouts), (2, 0));
    assert_eq!(s.last_error, None);
    assert_eq!(s.ping_backstop, 1);
    drop(s);
    drop((first, second));
    task.abort();
}
#[tokio::test(flavor = "current_thread")]
async fn backstop_without_a_radio_edge_counts_as_radio_on() {
    tokio::task::LocalSet::new()
        .run_until(timeout(Duration::from_secs(10), radio_on_scenario()))
        .await
        .unwrap();
}
async fn radio_on_scenario() {
    let dir = Temp::new();
    let server = TcpListener::bind("127.0.0.1:0").await.unwrap();
    let token = "radio".to_string();
    let clock = Manual::new();
    let delivery = delivery(&dir.0, clock.clone(), Rc::new(FakePost::default()));
    let config = Rc::new(state::Config {
        server: format!("ws://{}/ws", server.local_addr().unwrap()),
        token: token.clone(),
        ..Default::default()
    });
    let stats = state::Status::new(config.server.clone(), "boottime", Default::default());
    let (events, rx) = broadcast::channel(32);
    let engine = conn::Engine {
        config,
        clock: clock.clone(),
        locks: delivery.locks.clone(),
        monitor: Rc::new(FakeNet),
        routes: Rc::new(FakeNet),
        events: rx,
        delivery: delivery.clone(),
        store: Rc::new(state::Store::open(&dir.0, 0).unwrap()),
        stats: stats.clone(),
        log: delivery.log.clone(),
        bridge: fcm::Bridge::new(),
    };
    stats.borrow_mut().uevent_active = true;
    let task = tokio::task::spawn_local(engine.run());
    let mut peer = accept(&server, &token).await;
    recv(&mut peer).await;
    send(&mut peer, json!({"t":"hello_ok","epoch":"e"})).await;
    observed(|| stats.borrow().connected).await;
    let counts = || {
        let s = stats.borrow();
        (s.ping_backstop, s.ping_radio_on)
    };
    let successes = || stats.borrow().nets["mobile"].successes;
    let settle = || tokio::time::sleep(Duration::from_millis(600));

    // No radio edge has reached this connection yet, so its silence proves nothing.
    clock.set(240_000);
    assert_eq!(recv(&mut peer).await, json!({"t":"p"}));
    send(&mut peer, json!({"t":"P"})).await;
    observed(|| successes() == 1).await;
    settle().await;
    assert_eq!(counts(), (1, 0));
    // Another app's edge, too early to ride, shows the edges are visible.
    clock.set(300_000);
    events.send(netmon::Event::Radio(Some(115))).unwrap();
    observed(|| stats.borrow().radio.matched == 1).await;

    // The radio is already on: the backstop raises no edge on this network, so it woke nothing.
    // An edge on another network says nothing about this one.
    clock.set(480_000);
    assert_eq!(recv(&mut peer).await, json!({"t":"p"}));
    events.send(netmon::Event::Radio(Some(118))).unwrap();
    send(&mut peer, json!({"t":"P"})).await;
    observed(|| counts() == (1, 1)).await;

    // The radio was idle: the ping's own edge may arrive only after the pong.
    clock.set(720_000);
    assert_eq!(recv(&mut peer).await, json!({"t":"p"}));
    send(&mut peer, json!({"t":"P"})).await;
    observed(|| successes() == 3).await;
    events.send(netmon::Event::Radio(Some(115))).unwrap();
    settle().await;
    assert_eq!(counts(), (2, 1));

    // A probe is never reclassified.
    clock.set(1_080_000);
    assert_eq!(recv(&mut peer).await, json!({"t":"p"}));
    send(&mut peer, json!({"t":"P"})).await;
    observed(|| stats.borrow().nets["mobile"].t == 360).await;
    assert_eq!((counts(), stats.borrow().ping_probe), ((2, 1), 1));

    // A network change or lost uevents may have hidden the edge.
    clock.set(1_440_000);
    assert_eq!(recv(&mut peer).await, json!({"t":"p"}));
    events.send(netmon::Event::Rules).unwrap();
    send(&mut peer, json!({"t":"P"})).await;
    observed(|| successes() == 1).await;
    settle().await;
    clock.set(1_800_000);
    assert_eq!(recv(&mut peer).await, json!({"t":"p"}));
    events.send(netmon::Event::RadioLost).unwrap();
    send(&mut peer, json!({"t":"P"})).await;
    observed(|| successes() == 2).await;
    settle().await;
    assert_eq!(counts(), (4, 1));

    // Without a working uevent listener nothing is reclassified.
    stats.borrow_mut().uevent_active = false;
    clock.set(2_160_000);
    assert_eq!(recv(&mut peer).await, json!({"t":"p"}));
    send(&mut peer, json!({"t":"P"})).await;
    observed(|| successes() == 3).await;
    settle().await;
    assert_eq!(counts(), (5, 1));
    drop(peer);
    task.abort();
}
#[tokio::test(flavor = "current_thread")]
async fn direct_first_and_the_vpn_only_when_direct_fails() {
    tokio::task::LocalSet::new()
        .run_until(timeout(Duration::from_secs(20), vpn_scenario()))
        .await
        .unwrap();
}
async fn vpn_scenario() {
    use netmon::Path::{Direct, System};
    let dir = Temp::new();
    let server = TcpListener::bind("127.0.0.1:0").await.unwrap();
    let token = "vpn".to_string();
    let clock = Manual::new();
    let delivery = delivery(&dir.0, clock.clone(), Rc::new(FakePost::default()));
    let config = Rc::new(state::Config {
        server: format!("ws://{}/ws", server.local_addr().unwrap()),
        token: token.clone(),
        ..Default::default()
    });
    let stats = state::Status::new(config.server.clone(), "boottime", Default::default());
    let net = Rc::new(VpnNet {
        vpn: Cell::new(true),
        direct: Cell::new(true),
        prepared: RefCell::default(),
    });
    let (_events, rx) = broadcast::channel(32);
    let engine = conn::Engine {
        config,
        clock: clock.clone(),
        locks: delivery.locks.clone(),
        monitor: Rc::new(FakeNet),
        routes: net.clone(),
        events: rx,
        delivery: delivery.clone(),
        store: Rc::new(state::Store::open(&dir.0, 0).unwrap()),
        stats: stats.clone(),
        log: delivery.log.clone(),
        bridge: fcm::Bridge::new(),
    };
    let task = tokio::task::spawn_local(engine.run());
    let connected = |n: u64| {
        let stats = stats.clone();
        move || stats.borrow().connected && stats.borrow().reconnects == n
    };
    // A VPN is up but the server is reachable directly.
    let mut peer = accept(&server, &token).await;
    recv(&mut peer).await;
    send(&mut peer, json!({"t":"hello_ok","epoch":"e"})).await;
    observed(connected(0)).await;
    assert_eq!(*net.prepared.borrow(), [Direct]);

    // Only the VPN reaches the server.
    net.direct.set(false);
    drop(peer);
    observed(|| !stats.borrow().connected).await;
    clock.set(10_000);
    let mut peer = accept(&server, &token).await;
    recv(&mut peer).await;
    send(&mut peer, json!({"t":"hello_ok","epoch":"e"})).await;
    observed(connected(1)).await;
    assert_eq!(*net.prepared.borrow(), [Direct, Direct, System]);

    // Without a VPN there is nothing to fall back to.
    net.vpn.set(false);
    drop(peer);
    observed(|| !stats.borrow().connected).await;
    clock.set(20_000);
    observed(|| net.prepared.borrow().len() == 4).await;
    no_connection(&server, 300).await;
    assert_eq!(*net.prepared.borrow(), [Direct, Direct, System, Direct]);
    assert!(stats
        .borrow()
        .last_error
        .as_deref()
        .is_some_and(|e| e.contains("unreachable")));

    // A rejected token stays rejected through the VPN.
    net.vpn.set(true);
    net.direct.set(true);
    clock.set(100_000);
    let (mut rejected, _) = server.accept().await.unwrap();
    use tokio::io::{AsyncReadExt, AsyncWriteExt};
    let mut request = [0u8; 2048];
    assert!(rejected.read(&mut request).await.unwrap() > 0);
    rejected
        .write_all(b"HTTP/1.1 401 Unauthorized\r\nContent-Length: 0\r\n\r\n")
        .await
        .unwrap();
    observed(|| stats.borrow().auth_failed).await;
    no_connection(&server, 300).await;
    assert_eq!(
        *net.prepared.borrow(),
        [Direct, Direct, System, Direct, Direct]
    );
    task.abort();
}
#[tokio::test(flavor = "current_thread")]
async fn temporary_failure_has_one_immediate_retry_and_five_alarm_retries() {
    tokio::task::LocalSet::new()
        .run_until(async {
            let dir = Temp::new();
            let clock = Manual::new();
            let post = Rc::new(FakePost::default());
            post.results
                .borrow_mut()
                .extend((0..7).map(|_| Err("temporary".into())));
            let d = delivery(&dir.0, clock.clone(), post.clone());
            let task = tokio::task::spawn_local(async move {
                d.run(8, &json!({"to":"test.app"}), Rc::default()).await
            });
            observed(|| post.calls.borrow().len() == 2).await;
            for i in 1..=5 {
                clock.set(i * 60_000 - 1);
                tokio::task::yield_now().await;
                assert_eq!(post.calls.borrow().len(), i as usize + 1);
                clock.set(i * 60_000);
                observed(|| post.calls.borrow().len() == i as usize + 2).await;
            }
            assert_eq!(task.await.unwrap().as_deref(), Some("gave_up"));
        })
        .await
}
#[test]
fn protocol_shapes_and_invalid_frames() {
    use protocol::*;
    assert_eq!(encode(&Outgoing::Ping), r#"{"t":"p"}"#);
    let creds = |refresh, resume, id| {
        encode(&Outgoing::FcmCreds {
            android_id: "1",
            security_token: "2",
            refresh,
            resume,
            id,
        })
    };
    assert_eq!(
        creds(false, false, 0),
        r#"{"t":"fcm_creds","android_id":"1","security_token":"2"}"#
    );
    assert_eq!(
        creds(true, false, 3),
        r#"{"t":"fcm_creds","android_id":"1","security_token":"2","refresh":true,"id":3}"#
    );
    assert_eq!(
        creds(false, true, 4),
        r#"{"t":"fcm_creds","android_id":"1","security_token":"2","resume":true,"id":4}"#
    );
    assert_eq!(
        encode(&Outgoing::FcmDisable { id: 0 }),
        r#"{"t":"fcm_disable"}"#
    );
    assert_eq!(
        encode(&Outgoing::FcmStatus { id: 5 }),
        r#"{"t":"fcm_status","id":5}"#
    );
    assert!(matches!(parse(r#"{"t":"P"}"#), Ok(Incoming::Pong)));
    assert!(matches!(
        parse(r#"{"t":"icon","sha":"a","err":"not_found"}"#),
        Ok(Incoming::Icon {
            err: Some(_),
            png: None,
            ..
        })
    ));
    assert!(parse(r#"{"t":"msg","seq":-1,"ts":0,"m":{}}"#).is_err());
    assert!(matches!(parse(r#"{"t":"unknown"}"#), Ok(Incoming::Unknown)));
}
#[test]
fn icon_lru_count_bytes_digest_and_filename() {
    let temp = Temp::new();
    let icons = icons::Icons::open(temp.0.clone()).unwrap();
    assert!(icons.get("../etc").is_none());
    assert!(icons.put(&"0".repeat(64), "YQ==").unwrap().is_none());
    let mut shas = vec![];
    for i in 0u16..201 {
        let bytes = i.to_le_bytes();
        let sha = format!("{:x}", Sha256::digest(bytes));
        shas.push(sha.clone());
        if i == 200 {
            assert!(icons.get(&shas[0]).is_some());
        }
        icons.put(&sha, &STANDARD.encode(bytes)).unwrap();
    }
    assert!(icons.get(&shas[0]).is_some());
    assert!(icons.get(&shas[1]).is_none());
    for i in 0..161 {
        let bytes = vec![i as u8; 65536];
        let sha = format!("{:x}", Sha256::digest(&bytes));
        icons.put(&sha, &STANDARD.encode(&bytes)).unwrap();
    }
    let bytes: u64 = fs::read_dir(&temp.0)
        .unwrap()
        .map(|e| e.unwrap().metadata().unwrap().len())
        .sum();
    assert!(bytes <= 10 * 1024 * 1024);
    assert_eq!(fs::read_dir(&temp.0).unwrap().count(), 160);
}
#[test]
fn wakelock_is_reference_counted() {
    let dir = Temp::new();
    let power = Rc::new(FakePower::default());
    let locks = wakelock::Locks::new(power.clone(), log::Log::new(&dir.0, "warn").unwrap());
    let first = locks.guard();
    let second = locks.guard();
    assert_eq!(power.on.get(), 1);
    drop(first);
    assert_eq!(power.off.get(), 0);
    drop(second);
    assert_eq!(power.off.get(), 1);
}
#[test]
fn persisted_ack_survives_failed_replacement_and_runtime_status_stays_in_memory() {
    let dir = Temp::new();
    let store = state::Store::open(&dir.0, 0).unwrap();
    store
        .update(|s| {
            s.epoch = "first".into();
            s.ack = 12;
        })
        .unwrap();
    fs::create_dir(dir.0.join("state.json.tmp")).unwrap();
    assert!(store.update(|s| s.ack = 13).is_err());
    assert_eq!(store.saved.borrow().ack, 12);
    assert_eq!(
        state::Store::open(&dir.0, 0).unwrap().saved.borrow().ack,
        12
    );
    assert!(!dir.0.join("status.json").exists());
}
#[test]
fn log_rotates_at_one_mib() {
    let dir = Temp::new();
    let log = log::Log::new(&dir.0, "info").unwrap();
    fs::File::create(dir.0.join("xpushd.log"))
        .unwrap()
        .set_len(1024 * 1024)
        .unwrap();
    log.write("debug", "suppressed");
    assert!(!dir.0.join("xpushd.log.1").exists());
    log.write("warn", "rotation");
    assert_eq!(
        fs::metadata(dir.0.join("xpushd.log.1")).unwrap().len(),
        1024 * 1024
    );
    assert!(fs::read_to_string(dir.0.join("xpushd.log"))
        .unwrap()
        .ends_with("warn rotation\n"));
}
#[test]
fn status_contract_exposes_unix_lock_deadline_and_reboot_rebase_is_durable() {
    let dir = Temp::new();
    let until = clock::wall() + 300;
    let n = heartbeat::Network {
        t: 240,
        successes: 2,
        locked_until: until,
        ..Default::default()
    };
    let old = state::Saved {
        boot_id: "previous-boot".into(),
        nets: BTreeMap::from([("wifi".into(), n)]),
        heartbeat_rules: heartbeat::RULES,
        ..Default::default()
    };
    let path = dir.0.join("state.json");
    fs::write(&path, serde_json::to_vec(&old).unwrap()).unwrap();
    let store = state::Store::open(&dir.0, 1000).unwrap();
    let disk: state::Saved = serde_json::from_slice(&fs::read(&path).unwrap()).unwrap();
    assert_ne!(disk.boot_id, old.boot_id);
    assert_eq!(disk.nets, store.saved.borrow().nets);
    let earliest = 1000 + until.saturating_sub(clock::wall()) * 1000;
    assert!((earliest..=301_000).contains(&disk.nets["wifi"].lock_boot_ms));
    let status = state::Status::new(String::new(), "boottime", disk.nets);
    let data = serde_json::to_value(&*status.borrow()).unwrap();
    for field in [
        "running",
        "pid",
        "version",
        "started_at",
        "device",
        "root",
        "radio",
        "connected",
        "connected_since",
        "auth_failed",
        "server",
        "tls",
        "net_key",
        "iface",
        "t_current",
        "nets",
        "ping_piggyback",
        "ping_backstop",
        "ping_radio_on",
        "ping_probe",
        "pong_timeouts",
        "reconnects",
        "msgs_received",
        "msgs_failed",
        "fcm_received",
        "fcm_failed",
        "last_msg_at",
        "notifier_restarts",
        "uevent_active",
        "alarm_clock",
        "last_error",
    ] {
        assert!(data.get(field).is_some(), "missing {field}");
    }
    assert_eq!(
        data["nets"]["wifi"],
        json!({"t":240,"successes":2,"evidence":0,"locked_until":until})
    );
}
#[test]
fn recent_is_bounded_newest_first_and_truncates_unicode() {
    let stats = state::Status::new(String::new(), "boottime", Default::default());
    let mut s = stats.borrow_mut();
    let m = json!({"title":"推📨".repeat(23), "to":"test.app"});
    assert!(s.recent.is_empty());
    for seq in 1..=23 {
        s.record(seq, &m, None, 1234, 100);
    }
    s.record(0, &m, Some("not_allowed".into()), 2345, 45);
    assert_eq!(s.recent.len(), 20);
    assert_eq!(s.recent[0].seq, 0);
    assert_eq!(s.recent[0].at, 2);
    assert!(!s.recent[0].ok);
    assert_eq!(s.recent[1].title, "推📨".repeat(20));
    assert_eq!(s.recent[1].op, "post");
    assert!(s.recent.iter().skip(1).map(|r| r.seq).eq((5..=23).rev()));
    s.record(24, &json!({"op":"fcm","to":"com.relay"}), None, 3456, 9);
    assert_eq!(
        (s.recent[0].op.as_str(), s.recent[0].title.as_str()),
        ("fcm", "")
    );
}
#[tokio::test(flavor = "current_thread")]
async fn fcm_bridge_tracks_enabled_and_wakes_waiters() {
    let bridge = fcm::Bridge::new();
    assert_ne!(bridge.status()["enabled"], true);
    let waiter = bridge.updated.notified();
    tokio::pin!(waiter);
    waiter.as_mut().enable();
    bridge.set_status(json!({"enabled":true,"mcs":"connected"}));
    timeout(Duration::from_millis(50), waiter).await.unwrap();
    assert_eq!(bridge.version(), 1);
    assert!(bridge.next_id() > 0 && bridge.next_id() != bridge.next_id());
    bridge.request_status(7);
    assert_eq!(bridge.take().1, Some(7));
    assert_eq!(bridge.take().1, None);
    // A tagged answer stays findable after a later frame replaced the status.
    bridge.set_status(json!({"id":7,"enabled":true}));
    bridge.set_status(json!({"id":8,"enabled":false}));
    assert_eq!(bridge.reply(7).unwrap()["enabled"], true);
    assert_eq!(bridge.status()["id"], 8);
    assert!(bridge.reply(9).is_none());
}
#[tokio::test(flavor = "current_thread")]
async fn real_timerfd_shared_deadline_and_cancellation() {
    let alarm = clock::Alarm::open().unwrap();
    let run = async {
        let start = clock::boot();
        let mut cancelled = alarm.until(start + 2000);
        tokio::select! {biased; _=&mut cancelled=>panic!(),_=tokio::task::yield_now()=>{}}
        drop(cancelled);
        tokio::join!(
            alarm.until(start + 10),
            alarm.until(start + 25),
            alarm.until(start + 25)
        );
        assert!(clock::boot() >= start + 25);
        let mut spec: libc::itimerspec = unsafe { std::mem::zeroed() };
        assert_eq!(unsafe { libc::timerfd_gettime(alarm.raw(), &mut spec) }, 0);
        assert_eq!(
            (
                spec.it_value.tv_sec,
                spec.it_value.tv_nsec,
                spec.it_interval.tv_sec,
                spec.it_interval.tv_nsec
            ),
            (0, 0, 0, 0)
        );
    };
    tokio::select! {r=alarm.drive()=>panic!("{r:?}"),result=timeout(Duration::from_secs(2),run)=>result.unwrap()}
}
#[tokio::test(flavor = "current_thread")]
async fn real_rtnetlink_maps_loopback() {
    use netmon::Identify;
    let net = netmon::Routes
        .identify("127.0.0.1".parse().unwrap())
        .await
        .unwrap()
        .unwrap();
    assert_eq!(net.iface, "lo");
    assert_eq!(net.key, "lo");
    assert!(netmon::Routes
        .identify("192.0.2.99".parse().unwrap())
        .await
        .unwrap()
        .is_none());
}

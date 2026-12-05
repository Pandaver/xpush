use crate::{
    clock::{optional, short, wall, wall_ms, Clock, LocalFuture},
    delivery::{Command, Delivery, Link, Outcome, Progress},
    heartbeat::{Backoff, Heartbeat, Ping},
    log::Log,
    netmon::{net_type, Event, Identify, NetworkInfo},
    protocol::{self, Incoming, Outgoing},
    state::{report, Config, Stats, Store},
    wakelock::{Guard, Locks},
    wakeup_thread::Monitor,
};
use futures_util::{SinkExt, StreamExt};
use serde_json::Value;
use std::{
    cell::RefCell,
    collections::HashMap,
    convert::Infallible,
    fmt, io,
    net::{IpAddr, SocketAddr, ToSocketAddrs},
    os::fd::AsRawFd,
    process::Stdio,
    rc::Rc,
    time::Duration,
};
use tokio::{
    net::TcpStream,
    process::Command as Process,
    sync::{broadcast, mpsc, oneshot},
    time::Instant,
};
use tokio_tungstenite::{
    client_async_tls_with_config,
    tungstenite::{
        client::IntoClientRequest,
        http::{HeaderValue, Uri},
        protocol::WebSocketConfig,
        Error, Message,
    },
    Connector, MaybeTlsStream, WebSocketStream,
};
#[cfg(test)]
mod tests;

type Ws = WebSocketStream<MaybeTlsStream<TcpStream>>;
type Probe = LocalFuture<'static, io::Result<Option<NetworkInfo>>>;
/// How long another network must stay the default before the connection follows it.
const SWITCH_SETTLE: Duration = Duration::from_millis(if cfg!(test) { 200 } else { 5000 });
/// A pending move to the default network, keeping the device awake until it is decided.
struct Follow {
    index: u32,
    due: Instant,
    failures: u8,
    _awake: Guard,
}
#[derive(Debug)]
struct AuthDenied(u16);
impl fmt::Display for AuthDenied {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        write!(f, "WS HTTP {}", self.0)
    }
}
impl std::error::Error for AuthDenied {}
enum Disconnect {
    Io(io::Error),
    State(io::Error),
    PongTimeout,
    AddressRemoved,
    Replay,
    Switch,
}
impl From<io::Error> for Disconnect {
    fn from(e: io::Error) -> Self {
        Self::Io(e)
    }
}
impl fmt::Display for Disconnect {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            Self::Io(e) | Self::State(e) => write!(f, "{e}"),
            Self::PongTimeout => f.write_str("pong timeout"),
            Self::AddressRemoved => f.write_str("local address removed"),
            Self::Replay => f.write_str("continuing bounded replay"),
            Self::Switch => f.write_str("moving to the default network"),
        }
    }
}

pub fn resolver(host: &str, port: u16) -> io::Result<()> {
    for addr in (host, port).to_socket_addrs()? {
        println!("{addr}");
    }
    Ok(())
}
async fn resolve(host: &str, port: u16) -> io::Result<Vec<SocketAddr>> {
    let host = host
        .strip_prefix('[')
        .and_then(|h| h.strip_suffix(']'))
        .unwrap_or(host);
    if let Ok(ip) = host.parse::<IpAddr>() {
        return Ok(vec![SocketAddr::new(ip, port)]);
    }
    // bionic getaddrinfo may block inside netd. A disposable process makes its
    // deadline cancellable without a blocking pool or a thread surviving DNS.
    let out = Process::new(std::env::current_exe()?)
        .args(["--resolve", host, &port.to_string()])
        .stdin(Stdio::null())
        .stderr(Stdio::null())
        .stdout(Stdio::piped())
        .kill_on_drop(true)
        .output()
        .await?;
    if !out.status.success() {
        return Err(io::Error::other("DNS lookup failed"));
    }
    let addrs = std::str::from_utf8(&out.stdout)
        .map_err(io::Error::other)?
        .lines()
        .map(|v| v.parse().map_err(io::Error::other))
        .collect::<io::Result<Vec<_>>>()?;
    if addrs.is_empty() {
        return Err(io::Error::other("DNS returned no addresses"));
    }
    Ok(addrs)
}
fn sockopts(tcp: &TcpStream) -> io::Result<()> {
    tcp.set_nodelay(true)?;
    let ms: libc::c_int = 20_000;
    crate::clock::checked(unsafe {
        libc::setsockopt(
            tcp.as_raw_fd(),
            libc::IPPROTO_TCP,
            libc::TCP_USER_TIMEOUT,
            (&ms as *const libc::c_int).cast(),
            std::mem::size_of_val(&ms) as _,
        )
    })
}
/// Server host and port from the URL, the host without the brackets of an IPv6 literal.
fn endpoint(c: &Config) -> io::Result<(String, u16)> {
    let uri: Uri = c
        .server
        .parse()
        .map_err(|_| io::Error::other("invalid URI"))?;
    let port = uri.port_u16().unwrap_or(if uri.scheme_str() == Some("ws") {
        80
    } else {
        443
    });
    let host = uri.host().ok_or_else(|| io::Error::other("missing host"))?;
    let host = host
        .strip_prefix('[')
        .and_then(|h| h.strip_suffix(']'))
        .unwrap_or(host);
    Ok((host.to_owned(), port))
}
async fn connect(
    c: &Config,
    connector: &Connector,
    monitor: &dyn Monitor,
) -> io::Result<(Ws, IpAddr, SocketAddr)> {
    let (host, port) = endpoint(c)?;
    let addrs = short(5, resolve(&host, port)).await?;
    let tcp = short(5, TcpStream::connect(&addrs[..])).await?;
    sockopts(&tcp)?;
    monitor.watch(tcp.as_raw_fd())?;
    let addr = tcp.local_addr()?.ip();
    let peer = tcp.peer_addr()?;
    let mut req = c
        .server
        .as_str()
        .into_client_request()
        .map_err(|_| io::Error::other("invalid WebSocket URL"))?;
    let mut auth = HeaderValue::from_str(&format!("Bearer {}", c.token))
        .map_err(|_| io::Error::other("invalid authorization value"))?;
    auth.set_sensitive(true);
    req.headers_mut().insert("Authorization", auth);
    let config = WebSocketConfig::default()
        .max_message_size(Some(128 * 1024))
        .max_frame_size(Some(128 * 1024));
    let (ws, _) = short(10, async {
        client_async_tls_with_config(req, tcp, Some(config), Some(connector.clone()))
            .await
            .map_err(|e| match e {
                Error::Http(r) if matches!(r.status().as_u16(), 401 | 403) => io::Error::new(
                    io::ErrorKind::PermissionDenied,
                    AuthDenied(r.status().as_u16()),
                ),
                Error::Http(r) => io::Error::other(format!("WS HTTP {}", r.status().as_u16())),
                _ => io::Error::other(format!("TLS/WS handshake: {e}")),
            })
    })
    .await?;
    Ok((ws, addr, peer))
}
async fn send(ws: &mut Ws, frame: Outgoing<'_>) -> io::Result<()> {
    short(10, async {
        ws.send(Message::text(protocol::encode(&frame)))
            .await
            .map_err(io::Error::other)
    })
    .await
}
async fn read(ws: &mut Ws) -> io::Result<Message> {
    ws.next()
        .await
        .ok_or_else(|| io::Error::new(io::ErrorKind::UnexpectedEof, "WS EOF"))?
        .map_err(io::Error::other)
}
async fn hello(ws: &mut Ws, store: &Store) -> io::Result<String> {
    let (epoch, ack) = {
        let s = store.saved.borrow();
        (s.epoch.clone(), s.ack)
    };
    send(
        ws,
        Outgoing::Hello {
            v: 1,
            epoch: &epoch,
            ack,
        },
    )
    .await?;
    if let Message::Text(t) = read(ws).await? {
        if let Incoming::Hello { epoch } = protocol::parse(&t)? {
            if !epoch.is_empty() {
                return Ok(epoch);
            }
        }
    }
    Err(io::Error::other("expected hello_ok with epoch"))
}

type Receipt = (String, u64, Rc<RefCell<Progress>>);
pub struct Engine {
    pub config: Rc<Config>,
    pub clock: Clock,
    pub locks: Rc<Locks>,
    pub monitor: Rc<dyn Monitor>,
    pub routes: Rc<dyn Identify>,
    pub events: broadcast::Receiver<Event>,
    pub delivery: Rc<Delivery>,
    pub store: Rc<Store>,
    pub stats: Stats,
    pub log: Log,
}
async fn net_event(rx: &mut broadcast::Receiver<Event>) -> Event {
    match rx.recv().await {
        Ok(e) => e,
        Err(broadcast::error::RecvError::Lagged(_)) => Event::Change,
        Err(broadcast::error::RecvError::Closed) => std::future::pending().await,
    }
}
impl Engine {
    fn sync(&self, hb: &Heartbeat) -> io::Result<()> {
        if self.store.saved.borrow().nets != hb.nets {
            self.store.update(|s| s.nets = hb.nets.clone())?;
        }
        let mut stats = self.stats.borrow_mut();
        if stats.nets != hb.nets {
            stats.nets = hb.nets.clone();
        }
        stats.t_current = hb.nets.get(&hb.key).map(|n| n.t);
        Ok(())
    }
    pub async fn run(mut self) -> io::Result<()> {
        let connector = crate::tls::connector(self.config.server_pin);
        let mut hb = Heartbeat::new(self.store.saved.borrow().nets.clone(), self.config.limits());
        let mut backoff = Backoff::default();
        let mut network = NetworkInfo::default();
        let receipt: Rc<RefCell<Option<Receipt>>> = Rc::default();
        let mut first = true;
        loop {
            while self.clock.now() < backoff.due {
                tokio::select! {
                    _ = self.clock.until(backoff.due) => {},
                    event = net_event(&mut self.events) => match event {
                        Event::Change => backoff.expedite(self.clock.now(), true),
                        Event::Radio(id) if network.key.is_empty() || network.matches(id) => {
                            backoff.expedite(self.clock.now(), false);
                        }
                        _ => {}
                    }
                }
            }
            backoff.start(self.clock.now());
            if !first {
                self.stats.borrow_mut().reconnects += 1;
            }
            first = false;
            let connected = {
                let _guard = self.locks.guard();
                let transport = short(20, connect(&self.config, &connector, &*self.monitor)).await;
                match transport {
                    Ok((mut ws, addr, peer)) => {
                        let _hello_guard = self.locks.guard();
                        short(10, hello(&mut ws, &self.store))
                            .await
                            .map(|epoch| (ws, addr, peer, epoch))
                    }
                    Err(e) => Err(e),
                }
            };
            let (ws, addr, peer, epoch) = match connected {
                Ok(v) => v,
                Err(e) => {
                    hb.connect_failed();
                    self.sync(&hb)?;
                    report(&self.stats, &self.log, &e.to_string());
                    if e.get_ref().is_some_and(|inner| inner.is::<AuthDenied>()) {
                        self.stats.borrow_mut().auth_failed = true;
                        backoff.auth_failed = true;
                        return std::future::pending().await;
                    }
                    backoff.failed(self.clock.now());
                    continue;
                }
            };
            let connected_at = self.clock.now();
            let _guard = self.locks.guard();
            self.store.update(|s| {
                if s.epoch != epoch {
                    s.epoch = epoch.clone();
                    s.ack = 0;
                }
            })?;
            network = match self.routes.identify(addr).await {
                Ok(Some(n)) => n,
                other => {
                    report(
                        &self.stats,
                        &self.log,
                        &format!("local interface lookup: {other:?}"),
                    );
                    NetworkInfo {
                        key: "other".into(),
                        ..Default::default()
                    }
                }
            };
            hb.connected(&network.key, connected_at, wall());
            self.sync(&hb)?;
            {
                let mut s = self.stats.borrow_mut();
                s.connected = true;
                s.connected_since = Some(wall());
                s.net_key = network.key.clone();
                s.net_type = net_type(&network.iface);
                s.iface = network.iface.clone();
            }
            self.log
                .write("info", &format!("connected via {}", network.key));
            drop(_guard);
            backoff.failures = 0;
            let result = self
                .online(
                    ws,
                    (addr, peer),
                    &mut network,
                    &mut hb,
                    &epoch,
                    receipt.clone(),
                )
                .await;
            self.delivery.link.replace(None);
            {
                let mut s = self.stats.borrow_mut();
                s.connected = false;
                s.net_type = None;
                s.connected_since = None;
            }
            let error = result.unwrap_err();
            if let Disconnect::State(e) = error {
                return Err(e);
            }
            let timeout = matches!(error, Disconnect::PongTimeout);
            let reroute = matches!(
                error,
                Disconnect::AddressRemoved | Disconnect::Replay | Disconnect::Switch
            );
            let ping_failed = hb.pending.is_some();
            if timeout {
                self.stats.borrow_mut().pong_timeouts += 1;
            }
            hb.lost(self.clock.now(), wall(), !reroute);
            self.sync(&hb)?;
            if matches!(error, Disconnect::Switch) {
                self.log.write("info", &error.to_string());
            } else {
                report(&self.stats, &self.log, &error.to_string());
            }
            if ping_failed || reroute {
                backoff.expedite(self.clock.now(), true);
            } else {
                backoff.failed(self.clock.now());
            }
        }
    }
    /// Network a new connection to the server would take now, normally Android's default.
    fn probe(&self, peer: SocketAddr) -> Probe {
        let routes = self.routes.clone();
        let config = self.config.clone();
        Box::pin(async move {
            if let Some(n) = routes.route(vec![peer]).await? {
                return Ok(Some(n));
            }
            // The default network lacks the peer's address family. Only addresses a reconnect
            // could use count: a name may resolve to another family, a literal stays itself.
            let (host, port) = endpoint(&config)?;
            routes.route(short(5, resolve(&host, port)).await?).await
        })
    }
    async fn online(
        &mut self,
        mut ws: Ws,
        // Local address and server address of this connection.
        (addr, peer): (IpAddr, SocketAddr),
        net: &mut NetworkInfo,
        hb: &mut Heartbeat,
        epoch: &str,
        receipt: Rc<RefCell<Option<Receipt>>>,
    ) -> Result<Infallible, Disconnect> {
        let (tx, mut commands) = mpsc::channel(16);
        self.delivery.link.replace(Some(tx.clone()));
        let (queue, rx) = mpsc::channel(1024);
        let mut worker = Box::pin(deliver_messages(
            self.delivery.clone(),
            self.store.clone(),
            self.stats.clone(),
            rx,
            tx,
            epoch,
            receipt,
        ));
        let mut icons: HashMap<String, Vec<oneshot::Sender<Option<String>>>> = HashMap::new();
        let mut pong: Option<(Instant, Guard)> = None;
        // Following the default network: one lookup in flight, whether the network changed
        // again while it ran, and the move it may lead to.
        let mut probe: Option<Probe> = None;
        let mut again = false;
        let mut follow: Option<Follow> = None;
        let mut outstanding = 0usize;
        let mut replay_tail = false;
        loop {
            enum Ready {
                Command(Command),
                Frame(Message),
                Alarm,
                Network(Event),
                Probe(io::Result<Option<NetworkInfo>>),
                Follow,
            }
            // A due move waits for the outstanding ping, so its outcome stays with this network.
            let follow_due = follow
                .as_ref()
                .filter(|_| pong.is_none() && probe.is_none())
                .map(|f| f.due);
            let ready = tokio::select! {
                biased;
                _ = optional(pong.as_ref().map(|(at, _)| tokio::time::sleep_until(*at))) => {
                    return Err(Disconnect::PongTimeout);
                }
                result = &mut worker => return result.map_err(Into::into),
                cmd = commands.recv() => Ready::Command(cmd.ok_or_else(|| io::Error::other("delivery stopped"))?),
                frame = read(&mut ws) => Ready::Frame(frame?),
                result = optional(probe.as_mut()) => Ready::Probe(result),
                _ = optional(follow_due.map(tokio::time::sleep_until)) => Ready::Follow,
                event = net_event(&mut self.events) => Ready::Network(event),
                _ = optional(hb.deadline(self.clock.now()).map(|due| self.clock.until(due))) => Ready::Alarm,
            };
            let check_alarm = matches!(ready, Ready::Alarm | Ready::Network(_));
            let mut ping = None;
            match ready {
                Ready::Command(cmd) => {
                    let _guard = self.locks.guard();
                    match cmd {
                        Command::Icon(sha, response) => {
                            if response.is_closed() {
                                continue;
                            }
                            icons.retain(|_, rs| {
                                rs.retain(|r| !r.is_closed());
                                !rs.is_empty()
                            });
                            if !icons.contains_key(&sha) {
                                send(&mut ws, Outgoing::Icon { sha: &sha }).await?;
                                hb.traffic(self.clock.now());
                            }
                            icons.entry(sha).or_default().push(response);
                        }
                        Command::Ack(seq, err, response) => {
                            send(
                                &mut ws,
                                Outgoing::Ack {
                                    seq,
                                    err: err.as_deref(),
                                },
                            )
                            .await?;
                            hb.traffic(self.clock.now());
                            if seq > self.store.saved.borrow().ack {
                                self.store
                                    .update(|s| s.ack = seq)
                                    .map_err(Disconnect::State)?;
                                if let Some(e) = err {
                                    *self.stats.borrow_mut().msgs_failed.entry(e).or_default() += 1;
                                }
                            }
                            let _ = response.send(());
                            outstanding -= 1;
                            if replay_tail && outstanding == 0 {
                                return Err(Disconnect::Replay);
                            }
                        }
                    }
                }
                Ready::Frame(frame) => {
                    let _guard = self.locks.guard();
                    let now = self.clock.now();
                    hb.traffic(now);
                    match frame {
                        Message::Text(t) => match protocol::parse(&t)? {
                            Incoming::Message { seq, ts, m } => {
                                let mut s = self.stats.borrow_mut();
                                s.msgs_received += 1;
                                s.last_msg_at = Some(wall());
                                // Finish and acknowledge the buffered prefix, then reconnect for
                                // the tail. Keep reading icon replies even during very large replays.
                                if !replay_tail {
                                    match queue.try_send((seq, ts, m)) {
                                        Ok(()) => outstanding += 1,
                                        Err(mpsc::error::TrySendError::Full(_)) => {
                                            replay_tail = true
                                        }
                                        Err(mpsc::error::TrySendError::Closed(_)) => {
                                            return Err(io::Error::other("delivery stopped").into())
                                        }
                                    }
                                }
                            }
                            Incoming::Pong => {
                                if hb.pong(now) {
                                    pong.take();
                                    self.sync(hb).map_err(Disconnect::State)?;
                                } else if hb.pending.is_some() {
                                    return Err(Disconnect::PongTimeout);
                                }
                            }
                            Incoming::Icon { sha, png, err } => {
                                if let Some(waiters) = icons.remove(&sha) {
                                    for waiter in waiters {
                                        let _ = waiter.send(if err.is_none() {
                                            png.clone()
                                        } else {
                                            None
                                        });
                                    }
                                }
                            }
                            Incoming::Hello { .. } => {
                                return Err(io::Error::other("duplicate hello_ok").into())
                            }
                        },
                        Message::Close(_) => return Err(io::Error::other("WS closed").into()),
                        _ => return Err(io::Error::other("expected text frame").into()),
                    }
                }
                Ready::Alarm => {}
                // Confirm the default network before moving.
                Ready::Follow => probe = Some(self.probe(peer)),
                Ready::Probe(_) if std::mem::take(&mut again) => {
                    // The network changed while this lookup ran; only a fresh answer counts.
                    probe = Some(self.probe(peer));
                }
                Ready::Probe(result) => {
                    probe = None;
                    match result {
                        Ok(Some(n)) if net.index != 0 && n.index != 0 && n.index != net.index => {
                            if follow.as_ref().is_some_and(|f| f.index == n.index) {
                                let f = follow.as_mut().unwrap();
                                f.failures = 0;
                                if pong.is_none() && Instant::now() >= f.due {
                                    return Err(Disconnect::Switch);
                                }
                            } else {
                                follow = Some(Follow {
                                    index: n.index,
                                    due: Instant::now() + SWITCH_SETTLE,
                                    failures: 0,
                                    _awake: self.locks.guard(),
                                });
                            }
                        }
                        // Back on this connection's network, or nothing reaches the server.
                        Ok(_) => follow = None,
                        Err(e) => {
                            self.log.write("warn", &format!("route lookup: {e}"));
                            // A pending move survives a few failed lookups, then waits for the
                            // next network change.
                            let give_up = follow.as_mut().is_some_and(|f| {
                                f.failures += 1;
                                f.due = Instant::now() + SWITCH_SETTLE;
                                f.failures > 3
                            });
                            if give_up {
                                follow = None;
                            }
                        }
                    }
                }
                Ready::Network(Event::Radio(id)) => {
                    if net.matches(id) {
                        self.stats.borrow_mut().radio.matched += 1;
                        ping = hb.radio(self.clock.now());
                    }
                }
                Ready::Network(Event::Change | Event::Rules) => {
                    let _guard = self.locks.guard();
                    match self.routes.identify(addr).await {
                        Ok(None) => return Err(Disconnect::AddressRemoved),
                        Ok(Some(n)) => {
                            if n.key != net.key {
                                hb.lost(self.clock.now(), wall(), false);
                                hb.connected(&n.key, self.clock.now(), wall());
                                pong.take();
                                self.sync(hb).map_err(Disconnect::State)?;
                            }
                            let mut s = self.stats.borrow_mut();
                            s.net_type = net_type(&n.iface);
                            s.net_key.clone_from(&n.key);
                            s.iface.clone_from(&n.iface);
                            *net = n;
                        }
                        Err(e) => report(&self.stats, &self.log, &format!("netlink refresh: {e}")),
                    }
                    // The address can outlive its network's turn as default: Android may keep
                    // cellular up after Wi-Fi returns. Check where a new connection would go.
                    if probe.is_some() {
                        again = true;
                    } else {
                        probe = Some(self.probe(peer));
                    }
                }
            }
            // Prefer a matching radio edge at the deadline; unrelated events cannot starve the timer.
            if check_alarm && ping.is_none() {
                ping = hb.alarm(self.clock.now());
            }
            if let Some(kind) = ping {
                let guard = self.locks.guard();
                let deadline = Instant::now() + Duration::from_secs(10);
                send(&mut ws, Outgoing::Ping).await?;
                pong = Some((deadline, guard));
                let mut s = self.stats.borrow_mut();
                match kind {
                    Ping::Backstop => s.ping_backstop += 1,
                    Ping::Probe => s.ping_probe += 1,
                    Ping::Piggyback => s.ping_piggyback += 1,
                }
            }
        }
    }
}
async fn deliver_messages(
    delivery: Rc<Delivery>,
    store: Rc<Store>,
    stats: Stats,
    mut rx: mpsc::Receiver<(u64, i64, Value)>,
    tx: Link,
    epoch: &str,
    receipt: Rc<RefCell<Option<Receipt>>>,
) -> io::Result<Infallible> {
    while let Some((seq, ts, m)) = rx.recv().await {
        let mut err: Outcome = None;
        if seq > store.saved.borrow().ack {
            let progress = {
                let mut previous = receipt.borrow_mut();
                if !previous
                    .as_ref()
                    .is_some_and(|(ep, n, _)| ep == epoch && *n == seq)
                {
                    *previous = Some((epoch.into(), seq, Rc::default()));
                }
                previous.as_ref().unwrap().2.clone()
            };
            let finished = progress.borrow().finished.clone();
            err = match finished {
                Some(outcome) => outcome,
                None => {
                    let outcome = delivery.run(seq, &m, progress.clone()).await;
                    progress.borrow_mut().finished = Some(outcome.clone());
                    let now = wall_ms();
                    let latency = (i128::from(now) - i128::from(ts)).clamp(0, u64::MAX.into());
                    stats
                        .borrow_mut()
                        .record(seq, &m, outcome.clone(), now, latency as u64);
                    outcome
                }
            };
        }
        let (done, ack) = oneshot::channel();
        tx.send(Command::Ack(seq, err, done))
            .await
            .map_err(io::Error::other)?;
        ack.await.map_err(io::Error::other)?;
        if receipt
            .borrow()
            .as_ref()
            .is_some_and(|(ep, n, _)| ep == epoch && *n == seq)
        {
            receipt.replace(None);
        }
    }
    Err(io::Error::other("message queue closed"))
}

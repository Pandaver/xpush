use crate::clock::{checked, owned, short, LocalFuture};
use std::{
    collections::BTreeMap,
    ffi::{CStr, CString},
    io,
    mem::{size_of, zeroed},
    net::{IpAddr, Ipv4Addr, Ipv6Addr, SocketAddr, UdpSocket},
    os::fd::{AsRawFd, OwnedFd, RawFd},
};
use tokio::{io::unix::AsyncFd, sync::broadcast};

pub struct Netlink(AsyncFd<OwnedFd>);
impl AsRawFd for Netlink {
    fn as_raw_fd(&self) -> std::os::fd::RawFd {
        self.0.as_raw_fd()
    }
}
#[cfg(test)]
mod tests;
impl Netlink {
    pub fn open(protocol: i32, groups: u32) -> io::Result<Self> {
        let fd = owned(unsafe {
            libc::socket(
                libc::AF_NETLINK,
                libc::SOCK_RAW | libc::SOCK_NONBLOCK | libc::SOCK_CLOEXEC,
                protocol,
            )
        })?;
        let mut a: libc::sockaddr_nl = unsafe { zeroed() };
        a.nl_family = libc::AF_NETLINK as _;
        a.nl_groups = groups;
        checked(unsafe {
            libc::bind(
                fd.as_raw_fd(),
                (&a as *const libc::sockaddr_nl).cast(),
                size_of::<libc::sockaddr_nl>() as _,
            )
        })?;
        Ok(Self(crate::clock::readable(fd)?))
    }
    pub async fn packet(&self) -> io::Result<Vec<u8>> {
        loop {
            let mut ready = self.0.readable().await?;
            let result = ready.try_io(|fd| {
                let mut a: libc::sockaddr_nl = unsafe { zeroed() };
                let mut len = size_of::<libc::sockaddr_nl>() as libc::socklen_t;
                let mut buf = vec![0u8; 65536];
                let n = unsafe {
                    libc::recvfrom(
                        fd.as_raw_fd(),
                        buf.as_mut_ptr().cast(),
                        buf.len(),
                        libc::MSG_TRUNC,
                        (&mut a as *mut libc::sockaddr_nl).cast(),
                        &mut len,
                    )
                };
                if n < 0 {
                    return Err(io::Error::last_os_error());
                }
                if n as usize > buf.len() {
                    return Err(io::Error::other("truncated netlink datagram"));
                }
                buf.truncate(n as usize);
                Ok((a.nl_pid, buf))
            });
            if let Ok(r) = result {
                let (pid, buf) = r?;
                if pid == 0 {
                    return Ok(buf);
                }
            }
        }
    }
    async fn dump(kind: u16, body: usize) -> io::Result<Vec<Vec<u8>>> {
        let sock = Self::open(libc::NETLINK_ROUTE, 0)?;
        let mut request = vec![0u8; 16 + body];
        let len = request.len() as u32;
        request[..4].copy_from_slice(&len.to_ne_bytes());
        request[4..6].copy_from_slice(&kind.to_ne_bytes());
        request[6..8].copy_from_slice(&0x301u16.to_ne_bytes()); // REQUEST | DUMP
        request[8..12].copy_from_slice(&1u32.to_ne_bytes());
        let mut kernel: libc::sockaddr_nl = unsafe { zeroed() };
        kernel.nl_family = libc::AF_NETLINK as _;
        checked(unsafe {
            libc::sendto(
                sock.0.as_raw_fd(),
                request.as_ptr().cast(),
                request.len(),
                0,
                (&kernel as *const libc::sockaddr_nl).cast(),
                size_of::<libc::sockaddr_nl>() as _,
            )
        } as i32)?;
        let mut out = vec![];
        loop {
            let packet = sock.packet().await?;
            for (header, data) in records(&packet, 16) {
                if number(&header[8..12]) != 1 {
                    continue;
                }
                if u16_at(header, 6) & 0x10 != 0 {
                    return Err(io::Error::other("netlink dump interrupted"));
                }
                match u16_at(header, 4) {
                    3 => return Ok(out),
                    2 => {
                        let err = number(data) as i32;
                        if err != 0 {
                            return Err(io::Error::from_raw_os_error(-err));
                        }
                    }
                    k if k == kind - 2 => out.push(data.to_vec()),
                    _ => {}
                }
            }
        }
    }
}
fn u16_at(v: &[u8], i: usize) -> u16 {
    u16::from_ne_bytes([v[i], v[i + 1]])
}
fn number(data: &[u8]) -> u32 {
    data.get(..4)
        .map(|v| u32::from_ne_bytes(v.try_into().unwrap()))
        .unwrap_or(0)
}
fn records(mut bytes: &[u8], header: usize) -> impl Iterator<Item = (&[u8], &[u8])> {
    std::iter::from_fn(move || {
        if bytes.len() < header {
            return None;
        }
        let len = if header == 16 {
            number(bytes) as usize
        } else {
            u16_at(bytes, 0) as usize
        };
        if len < header || len > bytes.len() {
            bytes = &[];
            return None;
        }
        let item = (&bytes[..header], &bytes[header..len]);
        bytes = bytes.get((len + 3) & !3..).unwrap_or_default();
        Some(item)
    })
}
fn attr(data: &[u8], offset: usize, kind: u16) -> Option<&[u8]> {
    records(data.get(offset..)?, 4)
        .find(|(h, _)| u16_at(h, 2) & 0x3fff == kind)
        .map(|(_, v)| v)
}
fn ip(data: &[u8]) -> Option<IpAddr> {
    match data.len() {
        4 => Some(Ipv4Addr::from(<[u8; 4]>::try_from(data).ok()?).into()),
        16 => Some(Ipv6Addr::from(<[u8; 16]>::try_from(data).ok()?).into()),
        _ => None,
    }
}
#[derive(Clone, Debug, Default)]
pub struct NetworkInfo {
    pub key: String,
    pub iface: String,
    pub index: u32,
    pub labels: BTreeMap<u32, u32>,
}
pub fn net_type(iface: &str) -> Option<&'static str> {
    let name = iface.strip_prefix("v4-").unwrap_or(iface);
    match name {
        "" => None,
        name if ["rmnet", "ccmni", "seth_lte", "sipa_eth"]
            .iter()
            .any(|prefix| name.starts_with(prefix)) =>
        {
            Some("mobile")
        }
        name if name.starts_with("wlan") => Some("wifi"),
        _ => Some("other"),
    }
}
impl NetworkInfo {
    fn from_interface(iface: String, index: u32, lookup: impl FnOnce(&str) -> u32) -> Self {
        let base = iface.strip_prefix("v4-");
        let index = base.map_or(index, lookup);
        let key = match net_type(&iface) {
            Some("mobile") => "mobile",
            Some("wifi") => "wifi",
            _ => base.unwrap_or(&iface),
        }
        .to_owned();
        Self {
            key,
            iface,
            index,
            labels: BTreeMap::new(),
        }
    }

    pub fn matches(&self, label: Option<u32>) -> bool {
        if let Some(id) = label.filter(|&id| id >= 100) {
            if let Some(&index) = self.labels.get(&id) {
                return index == self.index;
            }
        }
        match label {
            Some(1) => net_type(&self.iface) == Some("wifi"),
            _ => net_type(&self.iface) == Some("mobile"),
        }
    }
}
/// How a connection reaches the server.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Path {
    /// Over the physical default network past any VPN: root marks the socket the way
    /// `VpnService.protect` does.
    Direct,
    /// Wherever Android routes this process, a VPN included.
    System,
}
/// netd's fwmark bit that keeps a socket out of VPN routing rules (netd `Fwmark.h`).
const PROTECTED_FROM_VPN: u32 = 0x20000;
pub trait Identify {
    fn identify(&self, addr: IpAddr) -> LocalFuture<'_, io::Result<Option<NetworkInfo>>>;
    /// Network a new connection on `path` to the first reachable target would take now,
    /// normally Android's default network; `None` when no target is reachable.
    fn route(
        &self,
        targets: Vec<SocketAddr>,
        path: Path,
    ) -> LocalFuture<'_, io::Result<Option<NetworkInfo>>>;
    /// netId of the physical default network a direct connection takes; `None` when this
    /// process may not mark its sockets or no network is up.
    fn netid(&self) -> Option<u32>;
    /// Prepares a socket for `path` before it connects.
    fn prepare(&self, fd: RawFd, path: Path) -> io::Result<()>;
}
pub struct Routes;
impl Identify for Routes {
    fn identify(&self, addr: IpAddr) -> LocalFuture<'_, io::Result<Option<NetworkInfo>>> {
        Box::pin(short(2, identify(addr)))
    }
    fn route(
        &self,
        targets: Vec<SocketAddr>,
        path: Path,
    ) -> LocalFuture<'_, io::Result<Option<NetworkInfo>>> {
        Box::pin(async move {
            for target in targets {
                match source(target, path) {
                    Ok(addr) => return short(2, identify(addr)).await,
                    Err(e)
                        if matches!(
                            e.raw_os_error(),
                            Some(libc::ENETUNREACH | libc::EHOSTUNREACH | libc::EADDRNOTAVAIL)
                        ) => {}
                    Err(e) => return Err(e),
                }
            }
            Ok(None)
        })
    }
    fn netid(&self) -> Option<u32> {
        direct_netid().ok().filter(|&id| id != 0)
    }
    fn prepare(&self, fd: RawFd, path: Path) -> io::Result<()> {
        mark(fd, path)
    }
}
/// Marks a socket for `path` before it connects. netd keeps the bit when it assigns the netId
/// on connect and then picks the physical default network instead of a VPN.
fn mark(fd: RawFd, path: Path) -> io::Result<()> {
    if path == Path::System {
        return Ok(());
    }
    let mark = PROTECTED_FROM_VPN;
    checked(unsafe {
        libc::setsockopt(
            fd,
            libc::SOL_SOCKET,
            libc::SO_MARK,
            (&mark as *const u32).cast(),
            size_of::<u32>() as _,
        )
    })
}
/// netId netd assigns a direct connection. netd marks a socket before the kernel connects it, so
/// even a failed connect to an unroutable address leaves the netId behind.
fn direct_netid() -> io::Result<u32> {
    let socket = UdpSocket::bind((Ipv4Addr::UNSPECIFIED, 0))?;
    mark(socket.as_raw_fd(), Path::Direct)?;
    let _ = socket.connect((Ipv4Addr::new(192, 0, 2, 1), 9));
    let mut value = 0u32;
    let mut len = size_of::<u32>() as libc::socklen_t;
    checked(unsafe {
        libc::getsockopt(
            socket.as_raw_fd(),
            libc::SOL_SOCKET,
            libc::SO_MARK,
            (&mut value as *mut u32).cast(),
            &mut len,
        )
    })?;
    Ok(value & 0xffff)
}
/// Source address the kernel picks for `target`. Connecting a UDP socket sends nothing; bionic
/// marks it through netd exactly like the TCP connect that would follow, the same short step.
fn source(target: SocketAddr, path: Path) -> io::Result<IpAddr> {
    let any = match target {
        SocketAddr::V4(_) => SocketAddr::from((Ipv4Addr::UNSPECIFIED, 0)),
        SocketAddr::V6(_) => SocketAddr::from((Ipv6Addr::UNSPECIFIED, 0)),
    };
    let socket = UdpSocket::bind(any)?;
    mark(socket.as_raw_fd(), path)?;
    socket.connect(target)?;
    Ok(socket.local_addr()?.ip())
}
async fn identify(addr: IpAddr) -> io::Result<Option<NetworkInfo>> {
    let addresses = Netlink::dump(22, 8).await?;
    let Some(a) = addresses
        .iter()
        .find(|a| attr(a, 8, 2).or_else(|| attr(a, 8, 1)).and_then(ip) == Some(addr))
    else {
        return Ok(None);
    };
    let index = number(&a[4..]);
    let mut name = [0 as libc::c_char; libc::IF_NAMESIZE];
    if unsafe { libc::if_indextoname(index, name.as_mut_ptr()) }.is_null() {
        return Err(io::Error::last_os_error());
    }
    let iface = unsafe { CStr::from_ptr(name.as_ptr()) }
        .to_string_lossy()
        .into_owned();
    let mut network = NetworkInfo::from_interface(iface, index, |base| {
        // The kernel name came from if_indextoname, so it contains no interior NUL.
        let name = CString::new(base).unwrap();
        unsafe { libc::if_nametoindex(name.as_ptr()) }
    });
    if net_type(&network.iface) == Some("wifi") && network.index != 0 {
        let routes = Netlink::dump(26, 12).await.unwrap_or_default();
        let neighbors = Netlink::dump(30, 12).await.unwrap_or_default();
        if let Some(mac) = gateway_mac(network.index, &routes, &neighbors, addr.is_ipv6()) {
            network.key = format!("wifi:{mac}");
        }
    }
    network.labels = rule_labels(&Netlink::dump(34, 12).await.unwrap_or_default());
    Ok(Some(network))
}
fn rule_labels(rules: &[Vec<u8>]) -> BTreeMap<u32, u32> {
    let mut labels = BTreeMap::new();
    for r in rules {
        if r.len() < 12 || r[7] != 1 {
            continue;
        } // FR_ACT_TO_TBL
        let table = attr(r, 12, 15).map(number).unwrap_or(r[4] as u32);
        let mask = attr(r, 12, 16).map(number).unwrap_or(u32::MAX);
        if table <= 1000 || mask & 0xffff != 0xffff {
            continue;
        }
        if let Some(mark) = attr(r, 12, 10) {
            labels.insert(number(mark) & 0xffff, table - 1000);
        }
    }
    labels
}
fn gateway_mac(index: u32, routes: &[Vec<u8>], neighbors: &[Vec<u8>], v6: bool) -> Option<String> {
    let mut candidates = vec![];
    for r in routes {
        if r.len() < 12
            || r[1] != 0
            || r[7] != 1
            || attr(r, 12, 15).map(number).unwrap_or(r[4] as u32) != 1000 + index
            || attr(r, 12, 4).map(number) != Some(index)
        {
            continue;
        }
        if let Some(gateway) = attr(r, 12, 5) {
            candidates.push((
                (gateway.len() == 16) != v6,
                attr(r, 12, 6).map(number).unwrap_or(0),
                gateway,
            ));
        }
    }
    candidates.sort_unstable();
    for (_, _, gw) in candidates {
        for n in neighbors {
            if n.len() < 12
                || number(&n[4..]) != index
                || u16_at(n, 8) & 0xdf == 0
                || attr(n, 12, 1) != Some(gw)
            {
                continue;
            }
            if let Some(m) = attr(n, 12, 2).filter(|m| m.len() == 6) {
                return Some(
                    m.iter()
                        .map(|b| format!("{b:02x}"))
                        .collect::<Vec<_>>()
                        .join(":"),
                );
            }
        }
    }
    None
}

#[derive(Clone, Copy, Debug)]
pub enum Event {
    Change,
    Rules,
    Radio(Option<u32>),
    /// The kernel dropped uevents; any of them may have been a radio edge.
    RadioLost,
}
pub fn subscribe() -> io::Result<Netlink> {
    // IPv4/IPv6 interface addresses, routes and policy rules.
    Netlink::open(
        libc::NETLINK_ROUTE,
        0x10 | 0x100 | 0x40 | 0x400 | 0x80 | 0x40000,
    )
}
pub async fn listen(sock: Netlink, events: broadcast::Sender<Event>) -> io::Result<()> {
    loop {
        let p = match sock.packet().await {
            Err(e) if e.raw_os_error() == Some(libc::ENOBUFS) => {
                let _ = events.send(Event::Change);
                continue;
            }
            r => r?,
        };
        let mut change = None;
        for (h, d) in records(&p, 16) {
            match u16_at(h, 4) {
                20 | 21 => {
                    change = Some(Event::Change);
                    break;
                }
                24 | 25 if d.len() >= 12 && d[1] == 0 => {
                    change = Some(Event::Change);
                    break;
                }
                32 | 33
                    if d.len() >= 12
                        && d[1] == 0
                        && d[2] == 0
                        && d[7] == 1
                        && attr(d, 12, 15).map(number).unwrap_or(d[4] as u32) > 1000
                        && attr(d, 12, 10).map(number).unwrap_or(0) & 0xffff == 0 =>
                {
                    // Android can switch the default network by changing a policy rule.
                    change = Some(Event::Change);
                    break;
                }
                32 | 33 => change = Some(Event::Rules),
                _ => {}
            }
        }
        if let Some(event) = change {
            let _ = events.send(event);
        }
    }
}

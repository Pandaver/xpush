use super::*;
use crate::tests::{FakeNet, Temp};
use base64::{engine::general_purpose::STANDARD, Engine as _};
use rcgen::{date_time_ymd, CertificateParams, KeyPair};
use rustls::{pki_types::PrivatePkcs8KeyDer, ServerConfig};
use sha2::{Digest, Sha256};
use std::{fs, sync::Arc};
use tokio::net::TcpListener;
use tokio_rustls::TlsAcceptor;
use tokio_tungstenite::accept_async;

#[test]
fn read_config_and_refresh_tls_status() {
    let dir = Temp::new();
    let file = dir.0.join("config.toml");
    let load = |setting: &str| {
        fs::write(
            &file,
            format!("server = \"wss://localhost/ws\"\ntoken = \"test\"\n{setting}\n"),
        )
        .unwrap();
        Config::read(&file)
    };
    let stats = crate::state::Status::new(String::new(), "boottime", Default::default());
    for (setting, pin) in [
        (String::new(), None),
        (
            format!("server_pin = \"sha256//{}\"", STANDARD.encode([1; 32])),
            Some([1; 32]),
        ),
        (
            format!("server_pin = \"sha256//{}\"", STANDARD.encode([2; 32])),
            Some([2; 32]),
        ),
        ("server_pin = \"\"".into(), None),
    ] {
        let config = load(&setting).unwrap();
        assert_eq!(config.server_pin, pin);
        stats.borrow_mut().apply_config(&config);
        assert_eq!(
            serde_json::to_value(&*stats.borrow()).unwrap()["tls"],
            if pin.is_some() { "pinned" } else { "ca" }
        );
    }
    for bad in [
        format!("sha512//{}", STANDARD.encode([0; 32])),
        format!("sha256//{}", STANDARD.encode([0; 31])),
        format!("sha256//{}", STANDARD.encode([0; 33])),
        format!("sha256//{}", "A".repeat(43)),
        format!("sha256//{}B=", "A".repeat(42)),
    ] {
        let error = load(&format!("server_pin = {bad:?}")).err().unwrap();
        assert_eq!(error.to_string(), "invalid server_pin");
    }
    assert_eq!(
        load("server_pin = 1").err().unwrap().to_string(),
        "invalid server_pin"
    );
}

#[tokio::test]
async fn ip_literals_resolve_without_the_dns_helper() {
    for addr in ["192.0.2.1:8443", "[2001:db8::1]:8443"] {
        let uri: Uri = format!("wss://{addr}/ws").parse().unwrap();
        let result = resolve(uri.host().unwrap(), uri.port_u16().unwrap(), None)
            .await
            .unwrap();
        assert_eq!(result, [addr.parse::<SocketAddr>().unwrap()]);
    }
}

async fn handshake(bind: &str, server: &TlsAcceptor, pin: Option<[u8; 32]>) -> io::Result<()> {
    let listener = TcpListener::bind(bind).await?;
    let config = Config {
        server: format!("wss://{}/ws", listener.local_addr()?),
        token: "test".into(),
        server_pin: pin,
        ..Default::default()
    };
    let accept = async {
        let (tcp, _) = listener.accept().await?;
        let tls = server.accept(tcp).await?;
        assert_eq!(
            tls.get_ref().1.protocol_version(),
            Some(rustls::ProtocolVersion::TLSv1_3)
        );
        accept_async(tls).await.map_err(io::Error::other)
    };
    let connector = crate::tls::connector(config.server_pin);
    let client = connect(
        &config,
        &connector,
        &FakeNet,
        &FakeNet,
        crate::netmon::Path::System,
        None,
    );
    let (client, server) = tokio::time::timeout(Duration::from_secs(5), async {
        tokio::join!(client, accept)
    })
    .await?;
    client?;
    server?;
    Ok(())
}

fn self_signed_server(expired: bool) -> (TlsAcceptor, [u8; 32]) {
    // Neither loopback address matches the certificate's SAN.
    let mut params = CertificateParams::new(vec!["other.example".into()]).unwrap();
    if expired {
        params.not_before = date_time_ymd(2000, 1, 1);
        params.not_after = date_time_ymd(2001, 1, 1);
    }
    let key = KeyPair::generate().unwrap();
    let cert = params.self_signed(&key).unwrap();
    let pin = Sha256::digest(key.public_key_der()).into();
    let server = ServerConfig::builder_with_protocol_versions(&[&rustls::version::TLS13])
        .with_no_client_auth()
        .with_single_cert(
            vec![cert.der().clone()],
            PrivatePkcs8KeyDer::from(key.serialize_der()).into(),
        )
        .unwrap();
    (TlsAcceptor::from(Arc::new(server)), pin)
}

#[tokio::test]
async fn pinned_wss_accepts_expired_certificate_for_another_host_over_ipv6() {
    let (server, pin) = self_signed_server(true);
    handshake("[::1]:0", &server, Some(pin)).await.unwrap();
}

#[tokio::test]
async fn wss_checks_pin_and_keeps_public_ca_validation() {
    let (server, mut pin) = self_signed_server(false);
    handshake("127.0.0.1:0", &server, Some(pin)).await.unwrap();
    pin[0] ^= 1;
    let mismatch = handshake("127.0.0.1:0", &server, Some(pin))
        .await
        .unwrap_err();
    assert!(
        mismatch
            .to_string()
            .contains("server certificate pin mismatch"),
        "{mismatch}"
    );
    let untrusted = handshake("127.0.0.1:0", &server, None).await.unwrap_err();
    assert!(
        untrusted.to_string().contains("UnknownIssuer"),
        "{untrusted}"
    );
}

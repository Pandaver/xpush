use rustls::{
    client::danger::{HandshakeSignatureValid, ServerCertVerified, ServerCertVerifier},
    crypto::{verify_tls13_signature, WebPkiSupportedAlgorithms},
    pki_types::{CertificateDer, ServerName, UnixTime},
    server::ParsedCertificate,
    ClientConfig, DigitallySignedStruct, Error, RootCertStore, SignatureScheme,
};
use sha2::{Digest, Sha256};
use std::sync::Arc;
use subtle::ConstantTimeEq;
use tokio_tungstenite::Connector;

pub fn connector(pin: Option<[u8; 32]>) -> Connector {
    let builder = ClientConfig::builder_with_protocol_versions(&[&rustls::version::TLS13]);
    let algorithms = builder.crypto_provider().signature_verification_algorithms;
    let builder = match pin {
        Some(expected) => builder
            .dangerous()
            .with_custom_certificate_verifier(Arc::new(PinnedVerifier {
                expected,
                algorithms,
            })),
        None => builder.with_root_certificates(RootCertStore::from_iter(
            webpki_roots::TLS_SERVER_ROOTS.iter().cloned(),
        )),
    };
    Connector::Rustls(Arc::new(builder.with_no_client_auth()))
}

#[derive(Debug)]
struct PinnedVerifier {
    expected: [u8; 32],
    algorithms: WebPkiSupportedAlgorithms,
}

fn public_key_digest(leaf: &CertificateDer<'_>) -> Result<[u8; 32], Error> {
    let spki = ParsedCertificate::try_from(leaf)?.subject_public_key_info();
    Ok(Sha256::digest(spki.as_ref()).into())
}

impl ServerCertVerifier for PinnedVerifier {
    fn verify_server_cert(
        &self,
        leaf: &CertificateDer<'_>,
        _: &[CertificateDer<'_>],
        _: &ServerName<'_>,
        _: &[u8],
        _: UnixTime,
    ) -> Result<ServerCertVerified, Error> {
        let actual = public_key_digest(leaf)?;
        if self.expected.ct_eq(&actual).into() {
            Ok(ServerCertVerified::assertion())
        } else {
            Err(Error::General("server certificate pin mismatch".into()))
        }
    }

    fn verify_tls12_signature(
        &self,
        _: &[u8],
        _: &CertificateDer<'_>,
        _: &DigitallySignedStruct,
    ) -> Result<HandshakeSignatureValid, Error> {
        Err(Error::General("TLS 1.2 is disabled".into()))
    }

    fn verify_tls13_signature(
        &self,
        message: &[u8],
        cert: &CertificateDer<'_>,
        signature: &DigitallySignedStruct,
    ) -> Result<HandshakeSignatureValid, Error> {
        verify_tls13_signature(message, cert, signature, &self.algorithms)
    }

    fn supported_verify_schemes(&self) -> Vec<SignatureScheme> {
        self.algorithms.supported_schemes()
    }
}

#[test]
fn shared_openssl_pin_vector() {
    use base64::{engine::general_purpose::STANDARD, Engine};
    use rustls::pki_types::pem::PemObject;

    let leaf =
        CertificateDer::from_pem_slice(include_bytes!("../tests/fixtures/t9-public-cert.pem"))
            .unwrap();
    let digest = public_key_digest(&leaf).unwrap();
    assert_eq!(
        format!("sha256//{}", STANDARD.encode(digest)),
        "sha256//L57ykVZd6LeaooxArB3YjdCZ6pVhGY0O19g5d7JHRSA="
    );
}

use serde::{Deserialize, Serialize};
use serde_json::Value;
use std::io;
#[derive(Debug, Deserialize)]
#[serde(tag = "t")]
pub enum Incoming {
    #[serde(rename = "hello_ok")]
    Hello {
        epoch: String,
        #[serde(default)]
        caps: Vec<String>,
    },
    #[serde(rename = "msg")]
    Message { seq: u64, ts: i64, m: Value },
    #[serde(rename = "P")]
    Pong,
    #[serde(rename = "icon")]
    Icon {
        sha: String,
        png: Option<String>,
        err: Option<String>,
    },
    #[serde(rename = "fcm_status_res")]
    FcmStatusRes {
        #[serde(flatten)]
        status: Value,
    },
    // Forward compatibility: an unrecognized frame type must not drop the
    // connection.
    #[serde(other)]
    Unknown,
}
#[derive(Debug, Serialize)]
#[serde(tag = "t", rename_all = "lowercase")]
pub enum Outgoing<'a> {
    Hello {
        v: u8,
        epoch: &'a str,
        ack: u64,
        client: Value,
        caps: &'a [&'a str],
    },
    Ack {
        seq: u64,
        #[serde(skip_serializing_if = "Option::is_none")]
        err: Option<&'a str>,
    },
    #[serde(rename = "p")]
    Ping,
    Icon {
        sha: &'a str,
    },
    #[serde(rename = "fcm_creds")]
    FcmCreds {
        android_id: &'a str,
        security_token: &'a str,
        #[serde(skip_serializing_if = "std::ops::Not::not")]
        refresh: bool,
        #[serde(skip_serializing_if = "std::ops::Not::not")]
        resume: bool,
        #[serde(skip_serializing_if = "is_zero")]
        id: u64,
    },
    #[serde(rename = "fcm_disable")]
    FcmDisable {
        #[serde(skip_serializing_if = "is_zero")]
        id: u64,
    },
    #[serde(rename = "fcm_status")]
    FcmStatus {
        #[serde(skip_serializing_if = "is_zero")]
        id: u64,
    },
}
fn is_zero(v: &u64) -> bool {
    *v == 0
}
pub fn parse(text: &str) -> io::Result<Incoming> {
    serde_json::from_str(text)
        .map_err(|_| io::Error::new(io::ErrorKind::InvalidData, "invalid server frame"))
}
pub fn encode(frame: &Outgoing<'_>) -> String {
    serde_json::to_string(frame).expect("wire frame serialization")
}

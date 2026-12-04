use super::*;
#[test]
fn status_network_type_follows_the_interface() {
    for (name, expected) in [
        ("", None),
        ("wlan0", Some("wifi")),
        ("rmnet_data0", Some("mobile")),
        ("ccmni1", Some("mobile")),
        ("tun0", Some("other")),
    ] {
        assert_eq!(net_type(name), expected);
    }
}
fn field(buf: &mut Vec<u8>, kind: u16, value: &[u8]) {
    buf.extend_from_slice(&((value.len() + 4) as u16).to_ne_bytes());
    buf.extend_from_slice(&kind.to_ne_bytes());
    buf.extend_from_slice(value);
    buf.resize((buf.len() + 3) & !3, 0);
}
#[test]
fn android_policy_maps_only_matching_low_bits_and_table() {
    let rule = |table: u32, mask: u32| {
        let mut r = vec![0; 12];
        r[7] = 1;
        field(&mut r, 15, &table.to_ne_bytes());
        field(&mut r, 16, &mask.to_ne_bytes());
        field(&mut r, 10, &0x10042u32.to_ne_bytes());
        r
    };
    let labels = rule_labels(&[rule(254, 0xffff), rule(1123, 0xff00), rule(1055, 0xffff)]);
    assert_eq!(labels, BTreeMap::from([(0x42, 55)]));
    let mut net = NetworkInfo {
        key: "mobile".into(),
        index: 55,
        labels,
        ..Default::default()
    };
    assert!(net.matches(Some(0x42)));
    assert!(net.matches(None));
    assert!(net.matches(Some(600)));
    net.index = 1;
    assert!(!net.matches(Some(0x42)));
    net.key = "wifi".into();
    assert!(!net.matches(None));
    assert!(!net.matches(Some(600)));
}
#[test]
fn gateway_mac_uses_matching_interface_table_family_and_default() {
    let gateway = [192, 0, 2, 1];
    let ifindex = 7u32;
    let route = |table: u32, prefix: u8| {
        let mut r = vec![0; 12];
        r[1] = prefix;
        r[7] = 1;
        field(&mut r, 15, &table.to_ne_bytes());
        field(&mut r, 4, &ifindex.to_ne_bytes());
        field(&mut r, 5, &gateway);
        r
    };
    let neighbor = |index: u32| {
        let mut n = vec![0; 12];
        n[4..8].copy_from_slice(&index.to_ne_bytes());
        n[8] = 4;
        field(&mut n, 1, &gateway);
        field(&mut n, 2, &[0xaa, 1, 2, 3, 4, 0xbb]);
        n
    };
    assert_eq!(
        gateway_mac(7, &[route(1007, 0)], &[neighbor(7)], false).as_deref(),
        Some("aa:01:02:03:04:bb")
    );
    assert!(gateway_mac(7, &[route(254, 0), route(1007, 24)], &[neighbor(7)], false).is_none());
    assert!(gateway_mac(7, &[route(1007, 0)], &[neighbor(8)], false).is_none());
}

use super::*;
#[test]
fn status_network_type_follows_the_interface() {
    for (name, expected) in [
        ("", None),
        ("wlan0", Some("wifi")),
        ("rmnet_data0", Some("mobile")),
        ("ccmni1", Some("mobile")),
        ("seth_lte0", Some("mobile")),
        ("sipa_eth2", Some("mobile")),
        ("v4-wlan0", Some("wifi")),
        ("v4-rmnet_data0", Some("mobile")),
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
        field(&mut r, 10, &0x10064u32.to_ne_bytes());
        r
    };
    let labels = rule_labels(&[rule(254, 0xffff), rule(1123, 0xff00), rule(1055, 0xffff)]);
    assert_eq!(labels, BTreeMap::from([(100, 55)]));
    let mut net = NetworkInfo {
        iface: "rmnet0".into(),
        index: 55,
        labels,
        ..Default::default()
    };
    assert!(net.matches(Some(100)));
    assert!(net.matches(None));
    assert!(net.matches(Some(600)));
    net.index = 1;
    assert!(!net.matches(Some(100)));
    net.iface = "wlan0".into();
    assert!(!net.matches(None));
    assert!(!net.matches(Some(600)));
}
#[test]
fn transport_labels_match_only_their_own_network() {
    for (iface, mobile, wifi) in [
        ("v4-sipa_eth0", true, false),
        ("v4-wlan0", false, true),
        ("tun0", false, false),
    ] {
        let net = NetworkInfo {
            iface: iface.into(),
            index: 7,
            labels: BTreeMap::from([(0, 7), (1, 7), (99, 7), (100, 7), (101, 8)]),
            ..Default::default()
        };
        assert_eq!(net.matches(Some(0)), mobile);
        assert_eq!(net.matches(Some(1)), wifi);
        assert_eq!(net.matches(Some(99)), mobile);
        assert!(net.matches(Some(100)));
        assert!(!net.matches(Some(101)));
        assert_eq!(net.matches(Some(102)), mobile);
    }
}
#[test]
fn clat_uses_the_underlying_link_for_its_key_and_policy_rules() {
    for (base, key) in [("wlan0", "wifi"), ("seth_lte1", "mobile"), ("tun0", "tun0")] {
        let link = format!("v4-{base}");
        let mut net = NetworkInfo::from_interface(link.clone(), 40, |name| {
            assert_eq!(name, base);
            7
        });
        assert_eq!(net.iface, link);
        assert_eq!(net.key, key);
        assert_eq!(net.index, 7);
        net.labels = BTreeMap::from([(100, 40), (101, 7)]);
        assert!(!net.matches(Some(100)));
        assert!(net.matches(Some(101)));
    }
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

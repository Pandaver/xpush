package fcm

import (
	"bytes"
	"testing"
)

// TestDataMessageDecode feeds hand-built proto bytes (field numbers written out
// explicitly, independent of our writer) to validate the decoder's field map.
func TestDataMessageDecode(t *testing.T) {
	// id(2)="m1", from(3)="s1", category(5)="com.x", token(6)="ck",
	// app_data(7)={key="k",value="v"}, persistent_id(9)="p1", ttl(17)=100,
	// sent(18)=7, device_user_id(16)=0, raw_data(21)=0x01 0x02.
	raw := []byte{
		0x12, 0x02, 'm', '1', // field 2, len 2
		0x1a, 0x02, 's', '1', // field 3
		0x2a, 0x05, 'c', 'o', 'm', '.', 'x', // field 5
		0x32, 0x02, 'c', 'k', // field 6
		0x3a, 0x06, 0x0a, 0x01, 'k', 0x12, 0x01, 'v', // field 7 sub {1:"k",2:"v"}
		0x4a, 0x02, 'p', '1', // field 9
		0x88, 0x01, 0x64, // field 17 varint 100
		0x90, 0x01, 0x07, // field 18 varint 7
		0xaa, 0x01, 0x02, 0x01, 0x02, // field 21 bytes {1,2}
	}
	var m DataMessageStanza
	if err := m.Unmarshal(raw); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if m.ID != "m1" || m.From != "s1" || m.Category != "com.x" || m.Token != "ck" || m.PersistentID != "p1" {
		t.Fatalf("string fields wrong: %+v", m)
	}
	if m.TTL != 100 || m.Sent != 7 {
		t.Fatalf("numeric fields wrong: ttl=%d sent=%d", m.TTL, m.Sent)
	}
	if len(m.AppData) != 1 || m.AppData[0].Key != "k" || m.AppData[0].Value != "v" {
		t.Fatalf("app_data wrong: %+v", m.AppData)
	}
	if !bytes.Equal(m.RawData, []byte{1, 2}) {
		t.Fatalf("raw_data wrong: %v", m.RawData)
	}
}

// TestLoginResponseDecode validates the login response / nested message mapping.
func TestLoginResponseDecode(t *testing.T) {
	// id(1)="x", error(3)={code(1)=5,message(2)="bad"}, heartbeat_config(7)={interval_ms(3)=60000}
	errSub := []byte{0x08, 0x05, 0x12, 0x03, 'b', 'a', 'd'}
	hc := []byte{0x18, 0xe0, 0xd4, 0x03} // field 3 varint 60000
	var raw []byte
	raw = append(raw, 0x0a, 0x01, 'x')
	raw = append(raw, 0x1a, byte(len(errSub)))
	raw = append(raw, errSub...)
	raw = append(raw, 0x3a, byte(len(hc)))
	raw = append(raw, hc...)
	var m LoginResponse
	if err := m.Unmarshal(raw); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if m.ID != "x" {
		t.Fatalf("id=%q", m.ID)
	}
	if m.Error == nil || m.Error.Code != 5 || m.Error.Message != "bad" {
		t.Fatalf("error wrong: %+v", m.Error)
	}
	if m.HeartbeatConfig == nil || m.HeartbeatConfig.IntervalMs != 60000 {
		t.Fatalf("hbconfig wrong: %+v", m.HeartbeatConfig)
	}
}

// TestLoginRequestMarshal re-reads our own encoding and checks field placement.
func TestLoginRequestMarshal(t *testing.T) {
	m := &LoginRequest{
		ID: "android-31", Domain: "mcs.android.com", User: "123", Resource: "123",
		AuthToken: "secret", DeviceID: "android-7b",
		Settings:    []Setting{{"new_vc", "1"}},
		UseRMQ2:     true,
		AuthService: authServiceAndroid,
		NetworkType: 1,
	}
	got := decodeFields(t, m.Marshal())
	want := map[int]string{1: "android-31", 2: "mcs.android.com", 3: "123", 4: "123", 5: "secret", 6: "android-7b"}
	for f, s := range want {
		if got.str[f] != s {
			t.Errorf("field %d = %q, want %q", f, got.str[f], s)
		}
	}
	if got.varint[14] != 1 {
		t.Errorf("use_rmq2 not set")
	}
	if got.varint[16] != authServiceAndroid {
		t.Errorf("auth_service = %d", got.varint[16])
	}
	if got.varint[17] != 1 {
		t.Errorf("network_type = %d", got.varint[17])
	}
	if _, ok := got.varint[12]; ok {
		t.Errorf("adaptive_heartbeat should be omitted when false")
	}
	// setting(8) is a sub-message; ensure present
	if _, ok := got.sub[8]; !ok {
		t.Errorf("setting field missing")
	}
}

// TestSelectiveAckRoundtrip builds an ack IqStanza and verifies the nested ids.
func TestSelectiveAckRoundtrip(t *testing.T) {
	sa := SelectiveAck{IDs: []string{"p1", "p2"}}
	iq := &IqStanza{Type: iqTypeSet, Extension: &Extension{ID: extSelectiveAck, Data: sa.marshal()}, LastStreamIDReceived: 3, hasLast: true}
	var dec IqStanza
	if err := dec.Unmarshal(iq.Marshal()); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if dec.Type != iqTypeSet || dec.LastStreamIDReceived != 3 {
		t.Fatalf("iq fields wrong: %+v", dec)
	}
	if dec.Extension == nil || dec.Extension.ID != extSelectiveAck {
		t.Fatalf("extension wrong: %+v", dec.Extension)
	}
	var got SelectiveAck
	r := pbReader{b: dec.Extension.Data}
	for !r.eof() {
		f, wire, err := r.key()
		if err != nil {
			t.Fatal(err)
		}
		if f == 1 && wire == wireBytes {
			v, _ := r.bytes()
			got.IDs = append(got.IDs, string(v))
		} else {
			r.skip(wire)
		}
	}
	if len(got.IDs) != 2 || got.IDs[0] != "p1" || got.IDs[1] != "p2" {
		t.Fatalf("selective ack ids wrong: %v", got.IDs)
	}
}

type fields struct {
	str    map[int]string
	varint map[int]uint64
	sub    map[int][]byte
}

func decodeFields(t *testing.T, b []byte) fields {
	t.Helper()
	f := fields{str: map[int]string{}, varint: map[int]uint64{}, sub: map[int][]byte{}}
	r := pbReader{b: b}
	for !r.eof() {
		field, wire, err := r.key()
		if err != nil {
			t.Fatalf("decode key: %v", err)
		}
		switch wire {
		case wireVarint:
			v, err := r.uvarint()
			if err != nil {
				t.Fatal(err)
			}
			f.varint[field] = v
		case wireBytes:
			v, err := r.bytes()
			if err != nil {
				t.Fatal(err)
			}
			// heuristic: field 8 is a sub-message, others treat as string
			if field == 8 {
				f.sub[field] = append([]byte(nil), v...)
			} else {
				f.str[field] = string(v)
			}
		default:
			if err := r.skip(wire); err != nil {
				t.Fatal(err)
			}
		}
	}
	return f
}

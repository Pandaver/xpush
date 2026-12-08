package fcm

// MCS message structs and (de)serialization. Field numbers and tag values come
// from Chromium google_apis/gcm/protocol/mcs.proto and base/mcs_util.h.

// MCS frame tags (the byte that precedes each message on the wire).
const (
	tagHeartbeatPing     = 0
	tagHeartbeatAck      = 1
	tagLoginRequest      = 2
	tagLoginResponse     = 3
	tagClose             = 4
	tagIqStanza          = 7
	tagDataMessageStanza = 8
	tagStreamErrorStanza = 10
)

const (
	mcsVersion         = 41 // protocol version byte sent as the first byte each direction
	extSelectiveAck    = 12 // Extension.id for SelectiveAck
	extStreamAck       = 13 // Extension.id for StreamAck
	authServiceAndroid = 2  // LoginRequest.AuthService.ANDROID_ID
	iqTypeSet          = 1  // IqStanza.IqType.SET
)

// Setting is a repeated name/value pair in LoginRequest.
type Setting struct{ Name, Value string }

func (s Setting) marshal() []byte {
	var w pbWriter
	w.str(1, s.Name)
	w.str(2, s.Value)
	return w.b
}

// LoginRequest (tag 2), client -> server.
type LoginRequest struct {
	ID                   string
	Domain               string
	User                 string
	Resource             string
	AuthToken            string
	DeviceID             string
	Settings             []Setting
	ReceivedPersistentID []string
	AdaptiveHeartbeat    bool
	UseRMQ2              bool
	AuthService          int32
	NetworkType          int32
}

func (m *LoginRequest) Marshal() []byte {
	var w pbWriter
	w.str(1, m.ID)
	w.str(2, m.Domain)
	w.str(3, m.User)
	w.str(4, m.Resource)
	w.str(5, m.AuthToken)
	if m.DeviceID != "" {
		w.str(6, m.DeviceID)
	}
	for _, s := range m.Settings {
		w.raw(8, s.marshal())
	}
	for _, id := range m.ReceivedPersistentID {
		w.str(10, id)
	}
	if m.AdaptiveHeartbeat {
		w.varint(12, 1)
	}
	if m.UseRMQ2 {
		w.varint(14, 1)
	}
	if m.AuthService != 0 {
		w.varint(16, uint64(uint32(m.AuthService)))
	}
	w.varint(17, uint64(uint32(m.NetworkType)))
	return w.b
}

// HeartbeatAck (tag 1), client -> server (and server -> client).
type HeartbeatAck struct {
	StreamID             int32
	LastStreamIDReceived int32
	hasLast              bool
}

func (m *HeartbeatAck) Marshal() []byte {
	var w pbWriter
	if m.StreamID != 0 {
		w.varint(1, uint64(uint32(m.StreamID)))
	}
	if m.hasLast || m.LastStreamIDReceived != 0 {
		w.varint(2, uint64(uint32(m.LastStreamIDReceived)))
	}
	return w.b
}

// HeartbeatPing (tag 0). Marshalled for client-initiated pings; also parsed
// when the server pings us.
type HeartbeatPing struct {
	LastStreamIDReceived int32
	Status               int64
	hasLast              bool
}

func (m *HeartbeatPing) Marshal() []byte {
	var w pbWriter
	if m.hasLast || m.LastStreamIDReceived != 0 {
		w.varint(2, uint64(uint32(m.LastStreamIDReceived)))
	}
	return w.b
}

func (m *HeartbeatPing) Unmarshal(b []byte) error {
	r := pbReader{b: b}
	for !r.eof() {
		field, wire, err := r.key()
		if err != nil {
			return err
		}
		switch {
		case field == 2 && wire == wireVarint:
			v, err := r.uvarint()
			if err != nil {
				return err
			}
			m.LastStreamIDReceived = int32(v)
			m.hasLast = true
		case field == 3 && wire == wireVarint:
			v, err := r.uvarint()
			if err != nil {
				return err
			}
			m.Status = int64(v)
		default:
			if err := r.skip(wire); err != nil {
				return err
			}
		}
	}
	return nil
}

// Extension carries a nested ack message inside an IqStanza.
type Extension struct {
	ID   int32
	Data []byte
}

func (e Extension) marshal() []byte {
	var w pbWriter
	w.varint(1, uint64(uint32(e.ID)))
	w.raw(2, e.Data)
	return w.b
}

// SelectiveAck lists persistent ids being acknowledged.
type SelectiveAck struct{ IDs []string }

func (s SelectiveAck) marshal() []byte {
	var w pbWriter
	for _, id := range s.IDs {
		w.str(1, id)
	}
	return w.b
}

// IqStanza (tag 7). Marshalled to send acks; parsed for server-initiated iq.
type IqStanza struct {
	Type                 int32
	ID                   string
	Extension            *Extension
	PersistentID         string
	LastStreamIDReceived int32
	hasLast              bool
}

func (m *IqStanza) Marshal() []byte {
	var w pbWriter
	w.varint(2, uint64(uint32(m.Type)))
	w.str(3, m.ID)
	if m.Extension != nil {
		w.raw(7, m.Extension.marshal())
	}
	if m.hasLast || m.LastStreamIDReceived != 0 {
		w.varint(10, uint64(uint32(m.LastStreamIDReceived)))
	}
	return w.b
}

func (m *IqStanza) Unmarshal(b []byte) error {
	r := pbReader{b: b}
	for !r.eof() {
		field, wire, err := r.key()
		if err != nil {
			return err
		}
		switch {
		case field == 2 && wire == wireVarint:
			v, err := r.uvarint()
			if err != nil {
				return err
			}
			m.Type = int32(v)
		case field == 3 && wire == wireBytes:
			v, err := r.bytes()
			if err != nil {
				return err
			}
			m.ID = string(v)
		case field == 7 && wire == wireBytes:
			v, err := r.bytes()
			if err != nil {
				return err
			}
			ext := &Extension{}
			if err := ext.unmarshal(v); err != nil {
				return err
			}
			m.Extension = ext
		case field == 8 && wire == wireBytes:
			v, err := r.bytes()
			if err != nil {
				return err
			}
			m.PersistentID = string(v)
		case field == 10 && wire == wireVarint:
			v, err := r.uvarint()
			if err != nil {
				return err
			}
			m.LastStreamIDReceived = int32(v)
			m.hasLast = true
		default:
			if err := r.skip(wire); err != nil {
				return err
			}
		}
	}
	return nil
}

func (e *Extension) unmarshal(b []byte) error {
	r := pbReader{b: b}
	for !r.eof() {
		field, wire, err := r.key()
		if err != nil {
			return err
		}
		switch {
		case field == 1 && wire == wireVarint:
			v, err := r.uvarint()
			if err != nil {
				return err
			}
			e.ID = int32(v)
		case field == 2 && wire == wireBytes:
			v, err := r.bytes()
			if err != nil {
				return err
			}
			e.Data = append([]byte(nil), v...)
		default:
			if err := r.skip(wire); err != nil {
				return err
			}
		}
	}
	return nil
}

// LoginResponse (tag 3), server -> client.
type LoginResponse struct {
	ID                   string
	Error                *ErrorInfo
	HeartbeatConfig      *HeartbeatConfig
	LastStreamIDReceived int32
	ServerTimestamp      int64
}

type ErrorInfo struct {
	Code    int32
	Message string
}

type HeartbeatConfig struct {
	IntervalMs int32
}

func (m *LoginResponse) Unmarshal(b []byte) error {
	r := pbReader{b: b}
	for !r.eof() {
		field, wire, err := r.key()
		if err != nil {
			return err
		}
		switch {
		case field == 1 && wire == wireBytes:
			v, err := r.bytes()
			if err != nil {
				return err
			}
			m.ID = string(v)
		case field == 3 && wire == wireBytes:
			v, err := r.bytes()
			if err != nil {
				return err
			}
			ei := &ErrorInfo{}
			if err := ei.unmarshal(v); err != nil {
				return err
			}
			m.Error = ei
		case field == 6 && wire == wireVarint:
			v, err := r.uvarint()
			if err != nil {
				return err
			}
			m.LastStreamIDReceived = int32(v)
		case field == 7 && wire == wireBytes:
			v, err := r.bytes()
			if err != nil {
				return err
			}
			hc := &HeartbeatConfig{}
			if err := hc.unmarshal(v); err != nil {
				return err
			}
			m.HeartbeatConfig = hc
		case field == 8 && wire == wireVarint:
			v, err := r.uvarint()
			if err != nil {
				return err
			}
			m.ServerTimestamp = int64(v)
		default:
			if err := r.skip(wire); err != nil {
				return err
			}
		}
	}
	return nil
}

func (m *ErrorInfo) unmarshal(b []byte) error {
	r := pbReader{b: b}
	for !r.eof() {
		field, wire, err := r.key()
		if err != nil {
			return err
		}
		switch {
		case field == 1 && wire == wireVarint:
			v, err := r.uvarint()
			if err != nil {
				return err
			}
			m.Code = int32(v)
		case field == 2 && wire == wireBytes:
			v, err := r.bytes()
			if err != nil {
				return err
			}
			m.Message = string(v)
		default:
			if err := r.skip(wire); err != nil {
				return err
			}
		}
	}
	return nil
}

func (m *HeartbeatConfig) unmarshal(b []byte) error {
	r := pbReader{b: b}
	for !r.eof() {
		field, wire, err := r.key()
		if err != nil {
			return err
		}
		switch {
		case field == 3 && wire == wireVarint:
			v, err := r.uvarint()
			if err != nil {
				return err
			}
			m.IntervalMs = int32(v)
		default:
			if err := r.skip(wire); err != nil {
				return err
			}
		}
	}
	return nil
}

// AppData is a key/value entry in a DataMessageStanza.
type AppData struct{ Key, Value string }

// DataMessageStanza (tag 8), server -> client: an inbound FCM message.
type DataMessageStanza struct {
	ID           string // message id (google.message_id)
	From         string // sender id
	Category     string // target package name
	Token        string // collapse key
	AppData      []AppData
	PersistentID string
	DeviceUserID int64
	TTL          int32
	Sent         int64 // seconds
	Status       int64
	RawData      []byte
}

func (m *DataMessageStanza) Unmarshal(b []byte) error {
	r := pbReader{b: b}
	for !r.eof() {
		field, wire, err := r.key()
		if err != nil {
			return err
		}
		switch {
		case field == 2 && wire == wireBytes:
			v, err := r.bytes()
			if err != nil {
				return err
			}
			m.ID = string(v)
		case field == 3 && wire == wireBytes:
			v, err := r.bytes()
			if err != nil {
				return err
			}
			m.From = string(v)
		case field == 5 && wire == wireBytes:
			v, err := r.bytes()
			if err != nil {
				return err
			}
			m.Category = string(v)
		case field == 6 && wire == wireBytes:
			v, err := r.bytes()
			if err != nil {
				return err
			}
			m.Token = string(v)
		case field == 7 && wire == wireBytes:
			v, err := r.bytes()
			if err != nil {
				return err
			}
			ad := AppData{}
			if err := unmarshalAppData(v, &ad); err != nil {
				return err
			}
			m.AppData = append(m.AppData, ad)
		case field == 9 && wire == wireBytes:
			v, err := r.bytes()
			if err != nil {
				return err
			}
			m.PersistentID = string(v)
		case field == 16 && wire == wireVarint:
			v, err := r.uvarint()
			if err != nil {
				return err
			}
			m.DeviceUserID = int64(v)
		case field == 17 && wire == wireVarint:
			v, err := r.uvarint()
			if err != nil {
				return err
			}
			m.TTL = int32(v)
		case field == 18 && wire == wireVarint:
			v, err := r.uvarint()
			if err != nil {
				return err
			}
			m.Sent = int64(v)
		case field == 20 && wire == wireVarint:
			v, err := r.uvarint()
			if err != nil {
				return err
			}
			m.Status = int64(v)
		case field == 21 && wire == wireBytes:
			v, err := r.bytes()
			if err != nil {
				return err
			}
			m.RawData = append([]byte(nil), v...)
		default:
			if err := r.skip(wire); err != nil {
				return err
			}
		}
	}
	return nil
}

func unmarshalAppData(b []byte, ad *AppData) error {
	r := pbReader{b: b}
	for !r.eof() {
		field, wire, err := r.key()
		if err != nil {
			return err
		}
		switch {
		case field == 1 && wire == wireBytes:
			v, err := r.bytes()
			if err != nil {
				return err
			}
			ad.Key = string(v)
		case field == 2 && wire == wireBytes:
			v, err := r.bytes()
			if err != nil {
				return err
			}
			ad.Value = string(v)
		default:
			if err := r.skip(wire); err != nil {
				return err
			}
		}
	}
	return nil
}

// StreamErrorStanza (tag 10), server -> client.
type StreamErrorStanza struct {
	Type string
	Text string
}

func (m *StreamErrorStanza) Unmarshal(b []byte) error {
	r := pbReader{b: b}
	for !r.eof() {
		field, wire, err := r.key()
		if err != nil {
			return err
		}
		switch {
		case field == 1 && wire == wireBytes:
			v, err := r.bytes()
			if err != nil {
				return err
			}
			m.Type = string(v)
		case field == 2 && wire == wireBytes:
			v, err := r.bytes()
			if err != nil {
				return err
			}
			m.Text = string(v)
		default:
			if err := r.skip(wire); err != nil {
				return err
			}
		}
	}
	return nil
}

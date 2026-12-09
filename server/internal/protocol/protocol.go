package protocol

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/coder/websocket"
)

type Message struct {
	Op           string `json:"op"`
	To           string `json:"to"`
	Title        string `json:"title,omitempty"`
	Body         string `json:"body,omitempty"`
	Link         string `json:"link,omitempty"`
	Channel      string `json:"channel,omitempty"`
	Importance   string `json:"importance,omitempty"`
	CollapseID   string `json:"collapse_id,omitempty"`
	Ref          int64  `json:"ref,omitempty"`
	UserID       int    `json:"user_id"`
	IconSHA      string `json:"icon_sha,omitempty"`
	SmallIconSHA string `json:"small_icon_sha,omitempty"`

	// FCM relay fields (op=="fcm"). The daemon re-injects these as a
	// com.google.android.c2dm.intent.RECEIVE broadcast to the target app.
	Data      map[string]string `json:"data,omitempty"`
	From      string            `json:"from,omitempty"`
	MessageID string            `json:"message_id,omitempty"`
	SentTime  int64             `json:"sent_time,omitempty"`
	TTL       int32             `json:"ttl,omitempty"`
	Priority  string            `json:"priority,omitempty"`
	RawData   string            `json:"raw_data_b64,omitempty"`
}

type Delivery struct {
	Type    string          `json:"t"`
	Seq     int64           `json:"seq"`
	TS      int64           `json:"ts"`
	Message json.RawMessage `json:"m"`
	Op      string          `json:"-"` // queue op; not sent on the wire
}

type Request struct {
	Client  json.RawMessage `json:"client,omitempty"`
	Type    string          `json:"t"`
	Version int             `json:"v,omitempty"`
	Epoch   string          `json:"epoch,omitempty"`
	Ack     *int64          `json:"ack,omitempty"`
	Seq     *int64          `json:"seq,omitempty"`
	Error   string          `json:"err,omitempty"`
	SHA     string          `json:"sha,omitempty"`
	Caps    []string        `json:"caps,omitempty"` // client capabilities in hello
	// FCM credential upload (t=="fcm_creds").
	AndroidID     string `json:"android_id,omitempty"`
	SecurityToken string `json:"security_token,omitempty"`
	// Refresh re-sends the credential of a running takeover and Resume turns a
	// paused one back on; neither may revive a takeover whose credential the
	// admin cleared (that needs a fresh, consented fcm_creds).
	Refresh bool `json:"refresh,omitempty"`
	Resume  bool `json:"resume,omitempty"`
	// ID tags an FCM control frame; the fcm_status_res answering it echoes it.
	ID uint64 `json:"id,omitempty"`
}

type Response struct {
	Type  string   `json:"t"`
	Epoch string   `json:"epoch,omitempty"`
	SHA   string   `json:"sha,omitempty"`
	PNG   []byte   `json:"png,omitempty"`
	Error string   `json:"err,omitempty"`
	Caps  []string `json:"caps,omitempty"` // server capabilities in hello_ok
}

var ErrFrame = errors.New("invalid frame")

func Read(ctx context.Context, conn *websocket.Conn, timeout time.Duration, dst any) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	kind, data, err := conn.Read(ctx)
	if err != nil {
		return err
	}
	if kind != websocket.MessageText || json.Unmarshal(data, dst) != nil {
		return ErrFrame
	}
	return nil
}

func Write(ctx context.Context, conn *websocket.Conn, frame any) error {
	data, err := json.Marshal(frame)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return conn.Write(ctx, websocket.MessageText, data)
}

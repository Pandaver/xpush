package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"xpush/server/internal/protocol"
	"xpush/server/internal/tlsidentity"
)

func TestSimulator(t *testing.T) {
	var key [32]byte
	rand.Read(key[:])
	token := hex.EncodeToString(key[:])
	icon := []byte("test icon bytes")
	digest := sha256.Sum256(icon)
	sha := hex.EncodeToString(digest[:])
	finished := make(chan error, 1)
	ctx, stop := context.WithTimeout(t.Context(), 3*time.Second)
	defer stop()
	peer := func(w http.ResponseWriter, r *http.Request) error {
		if r.Header.Get("Authorization") != "Bearer "+token {
			return errors.New("missing device credential")
		}
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return err
		}
		defer c.CloseNow()
		var req protocol.Request
		if err := protocol.Read(ctx, c, time.Second, &req); err != nil {
			return err
		}
		if req.Type != "hello" || req.Version != 1 || req.Epoch != "old" || req.Ack == nil || *req.Ack != 88 {
			return errors.New("bad hello")
		}
		if err := protocol.Write(ctx, c, protocol.Response{Type: "hello_ok", Epoch: "new"}); err != nil {
			return err
		}
		m := protocol.Message{Op: "post", To: "com.example", Title: "simulator", IconSHA: sha, SmallIconSHA: sha}
		if err := protocol.Write(ctx, c, map[string]any{"t": "msg", "seq": 1, "m": m}); err != nil {
			return err
		}
		var ack, requested, ping bool
		for !ack || !requested || !ping {
			var req protocol.Request
			if err := protocol.Read(ctx, c, time.Second, &req); err != nil {
				return err
			}
			switch req.Type {
			case "ack":
				if req.Seq == nil || *req.Seq != 1 {
					return errors.New("client did not reset ack on epoch change")
				}
				ack = true
			case "p":
				ping = true
				if err := protocol.Write(ctx, c, protocol.Response{Type: "P"}); err != nil {
					return err
				}
			case "icon":
				if req.SHA != sha || requested {
					return errors.New("incorrect icon request")
				}
				requested = true
				if err := protocol.Write(ctx, c, protocol.Response{Type: "icon", SHA: sha, PNG: icon}); err != nil {
					return err
				}
			default:
				return errors.New("unexpected client request")
			}
		}
		// A corrupt reply must stop the simulator with a digest error.
		return protocol.Write(ctx, c, protocol.Response{Type: "icon", SHA: sha, PNG: []byte("corrupt")})
	}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { finished <- peer(w, r) }))
	defer srv.Close()
	client, err := websocketClient(tlsidentity.Pin(srv.Certificate()), false)
	if err != nil {
		t.Fatal(err)
	}
	err = run(ctx, client, "ws"+strings.TrimPrefix(srv.URL, "http"), token, 15*time.Millisecond, "old", 88, "")
	if err == nil || err.Error() != "icon digest mismatch" {
		t.Fatal(err)
	}
	select {
	case err := <-finished:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

func TestClientVerificationModes(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) }))
	defer srv.Close()
	pin := tlsidentity.Pin(srv.Certificate())
	if _, err := websocketClient(pin, true); err == nil {
		t.Fatal("accepted both -pin and -insecure")
	}
	for _, tc := range []struct {
		name, pin         string
		insecure, success bool
	}{
		{"system CA", "", false, false}, {"wrong pin", "sha256//" + strings.Repeat("A", 43) + "=", false, false}, {"matching pin", pin, false, true}, {"debug", "", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, err := websocketClient(tc.pin, tc.insecure)
			if err != nil {
				t.Fatal(err)
			}
			defer client.CloseIdleConnections()
			resp, err := client.Get(srv.URL)
			if resp != nil {
				resp.Body.Close()
			}
			if (err == nil) != tc.success {
				t.Fatal("unexpected verification result", err)
			}
		})
	}
}

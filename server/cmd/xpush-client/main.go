package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/coder/websocket"

	"xpush/server/internal/protocol"
)

func main() {
	url := flag.String("url", "ws://127.0.0.1:18900/ws", "WebSocket endpoint")
	token := flag.String("token", os.Getenv("XPUSH_DEVICE_TOKEN"), "device token")
	ping := flag.Duration("ping", 60*time.Second, "heartbeat interval (0 disables)")
	epoch := flag.String("epoch", "", "previous epoch")
	ack := flag.Int64("ack", 0, "previous cumulative acknowledgment")
	icon := flag.String("icon", "", "request this icon SHA after hello")
	flag.Parse()
	if *token == "" || *ping < 0 || *ack < 0 {
		fmt.Fprintln(os.Stderr, "invalid token, ping interval or ack")
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, *url, *token, *ping, *epoch, *ack, *icon); err != nil && ctx.Err() == nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(ctx context.Context, url, token string, ping time.Duration, epoch string, ack int64, icon string) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	dial, stop := context.WithTimeout(ctx, 10*time.Second)
	conn, _, err := websocket.Dial(dial, url, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": []string{"Bearer " + token}}, CompressionMode: websocket.CompressionDisabled})
	stop()
	if err != nil {
		return err
	}
	defer conn.CloseNow()
	conn.SetReadLimit(128 << 10)
	write := func(req protocol.Request) error { return protocol.Write(ctx, conn, req) }
	if err := protocol.Write(ctx, conn, map[string]any{"t": "hello", "v": 1, "epoch": epoch, "ack": ack}); err != nil {
		return err
	}
	var hello protocol.Response
	if err := protocol.Read(ctx, conn, 10*time.Second, &hello); err != nil {
		return err
	}
	if hello.Type != "hello_ok" || hello.Epoch == "" {
		return protocol.ErrFrame
	}
	if epoch != hello.Epoch {
		ack = 0
	}
	fmt.Printf("hello_ok epoch=%s ack=%d\n", hello.Epoch, ack)
	if ping > 0 {
		go func() {
			ticker := time.NewTicker(ping)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					if err := write(protocol.Request{Type: "p"}); err != nil {
						cancel(err)
						return
					}
				}
			}
		}()
	}
	requested := make(map[string]bool)
	requestIcon := func(sha string) error {
		if sha == "" || requested[sha] {
			return nil
		}
		requested[sha] = true
		return write(protocol.Request{Type: "icon", SHA: sha})
	}
	if err := requestIcon(icon); err != nil {
		return err
	}
	for {
		var frame struct {
			protocol.Response
			Seq     int64           `json:"seq"`
			TS      int64           `json:"ts"`
			Message json.RawMessage `json:"m"`
		}
		if err := protocol.Read(ctx, conn, 2*time.Hour, &frame); err != nil {
			return err
		}
		switch frame.Type {
		case "msg":
			if frame.Seq > ack {
				var m protocol.Message
				if err := json.Unmarshal(frame.Message, &m); err != nil {
					return err
				}
				fmt.Printf("msg seq=%d ts=%d %s\n", frame.Seq, frame.TS, frame.Message)
				for _, sha := range []string{m.IconSHA, m.SmallIconSHA} {
					if err := requestIcon(sha); err != nil {
						return err
					}
				}
				ack = frame.Seq
			}
			if err := write(protocol.Request{Type: "ack", Seq: &ack}); err != nil {
				return err
			}
		case "icon":
			if frame.Error != "" {
				fmt.Printf("icon sha=%s err=%s\n", frame.SHA, frame.Error)
				continue
			}
			sum := sha256.Sum256(frame.PNG)
			if !strings.EqualFold(hex.EncodeToString(sum[:]), frame.SHA) {
				return errors.New("icon digest mismatch")
			}
			fmt.Printf("icon sha=%s bytes=%d\n", frame.SHA, len(frame.PNG))
		case "P":
			fmt.Println("P")
		default:
			return protocol.ErrFrame
		}
	}
}

package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"xpush/server/internal/config"
	"xpush/server/internal/server"
	"xpush/server/internal/store"
	"xpush/server/internal/tlsidentity"
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	path := os.Getenv("XPUSH_CONFIG")
	if path == "" {
		path = "/data/config.toml"
	}
	flag.StringVar(&path, "config", path, "TOML configuration file")
	flag.Parse()
	command := flag.Arg(0)
	if command == "reset-admin-password" || command == "reset-admin-2fa" || command == "show-pin" {
		// Accept -config on either side of the subcommand.
		flag.CommandLine.Parse(flag.Args()[1:])
		if flag.NArg() != 0 {
			fmt.Fprintln(os.Stderr, "unexpected positional argument")
			os.Exit(2)
		}
		var err error
		if command == "show-pin" {
			err = showPin(path, os.Stdout)
		} else if command == "reset-admin-2fa" {
			err = resetAdmin2FA(path, os.Stdout)
		} else {
			err = resetAdminPassword(path, os.Stdout)
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if flag.NArg() != 0 {
		if flag.NArg() != 1 || flag.Arg(0) != "hash-password" {
			fmt.Fprintln(os.Stderr, "unexpected positional argument")
			os.Exit(2)
		}
		hash, err := config.HashPassword(os.Stdin)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Println(hash)
		return
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, log, path); err != nil {
		log.Error("server_failed", "error", err)
		os.Exit(1)
	}
}

func resetAdminPassword(path string, out io.Writer) error {
	cfg, err := config.Load(path)
	if err != nil {
		return err
	}
	db, err := store.Open(filepath.Join(filepath.Dir(path), "xpush.db"))
	if err != nil {
		return err
	}
	defer db.Close()
	var factors bool
	if err := db.AdminTransaction(context.Background(), func(tx *store.AdminTx) error {
		enabled, keys, err := tx.FactorStatus()
		if err != nil {
			return err
		}
		factors = enabled || keys > 0
		return tx.ResetPassword()
	}); err != nil {
		return err
	}
	fmt.Fprintln(out, "已清除后台密码。重启服务后 30 分钟内打开 /admin/ 重新设置。")
	if cfg.AdminPasswordHash != "" {
		fmt.Fprintln(out, "配置文件中的 admin_password_hash 仍然生效，需要先删除它")
	}
	if factors {
		fmt.Fprintln(out, "两步验证和通行密钥保持不变；如需一并清除，运行 reset-admin-2fa。")
	}
	return nil
}

func resetAdmin2FA(path string, out io.Writer) error {
	if _, err := config.Load(path); err != nil {
		return err
	}
	db, err := store.Open(filepath.Join(filepath.Dir(path), "xpush.db"))
	if err != nil {
		return err
	}
	defer db.Close()
	enabled, keys, err := db.ResetAdmin2FA(context.Background())
	if err != nil {
		return err
	}
	state := "两步验证原本未开启"
	if enabled {
		state = "已关闭后台两步验证"
	}
	_, err = fmt.Fprintf(out, "%s，删除 %d 个通行密钥，并注销所有后台登录，立即生效。\n", state, keys)
	return err
}

func run(ctx context.Context, log *slog.Logger, path string) error {
	dir := filepath.Dir(path)
	probe, err := os.CreateTemp(dir, ".write-check-*")
	if err != nil {
		return fmt.Errorf("data directory must be writable (sudo chown -R 65532:65532 data): %w", err)
	}
	if err := errors.Join(probe.Close(), os.Remove(probe.Name())); err != nil {
		return fmt.Errorf("data directory must be writable (sudo chown -R 65532:65532 data): %w", err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		return err
	}
	if cfg.Missing {
		log.Info("config_missing_using_defaults", "path", path)
	}
	cert, err := loadCertificate(dir, log)
	if err != nil {
		return err
	}
	cfg.Pin, cfg.CertSHA256 = tlsidentity.Pin(cert.Leaf), tlsidentity.Fingerprint(cert.Leaf)
	db, err := store.Open(filepath.Join(dir, "xpush.db"))
	if err != nil {
		return err
	}
	defer db.Close()
	app, err := server.New(db, cfg, log)
	if err != nil {
		return err
	}
	listen := net.ListenConfig{KeepAlive: -1}
	ln, err := listen.Listen(ctx, "tcp", cfg.Listen)
	if err != nil {
		return err
	}
	defer ln.Close()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	httpServer := &http.Server{TLSConfig: &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{cert}}, Handler: app, ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 30 * time.Second,
		WriteTimeout: 30 * time.Second, IdleTimeout: 2 * time.Minute, MaxHeaderBytes: 32 << 10,
		ErrorLog:    slog.NewLogLogger(log.Handler(), slog.LevelError),
		BaseContext: func(net.Listener) context.Context { return ctx }}
	app.Cleanup(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(time.Hour)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				shutdown, stop := context.WithTimeout(context.Background(), 10*time.Second)
				defer stop()
				if err := httpServer.Shutdown(shutdown); err != nil {
					httpServer.Close()
				}
				return
			case <-ticker.C:
				app.Cleanup(ctx)
			}
		}
	}()
	log.Info("listening", "address", ln.Addr().String(), "mode", cfg.Mode, "pin", cfg.Pin, "cert_sha256", cfg.CertSHA256)
	err = httpServer.ServeTLS(ln, "", "")
	cancel()
	<-done
	app.WaitConnections()
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

package main

import (
	"context"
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
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	path := os.Getenv("XPUSH_CONFIG")
	if path == "" {
		path = "/data/config.toml"
	}
	flag.StringVar(&path, "config", path, "TOML configuration file")
	flag.Parse()
	if flag.Arg(0) == "reset-admin-password" {
		// Accept -config on either side of the subcommand.
		flag.CommandLine.Parse(flag.Args()[1:])
		if flag.NArg() != 0 {
			fmt.Fprintln(os.Stderr, "unexpected positional argument")
			os.Exit(2)
		}
		if err := resetAdminPassword(path, os.Stdout); err != nil {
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
	if err := db.ResetAdminPassword(context.Background()); err != nil {
		return err
	}
	fmt.Fprintln(out, "已清除后台密码。重启服务后 30 分钟内打开 /admin/ 重新设置。")
	if cfg.AdminPasswordHash != "" {
		fmt.Fprintln(out, "配置文件中的 admin_password_hash 仍然生效，需要先删除它")
	}
	return nil
}

func run(ctx context.Context, log *slog.Logger, path string) error {
	cfg, err := config.Load(path)
	if err != nil {
		return err
	}
	db, err := store.Open(filepath.Join(filepath.Dir(path), "xpush.db"))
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
	httpServer := &http.Server{Handler: app, ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 30 * time.Second,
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
	log.Info("listening", "address", ln.Addr().String())
	err = httpServer.Serve(ln)
	cancel()
	<-done
	app.WaitConnections()
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

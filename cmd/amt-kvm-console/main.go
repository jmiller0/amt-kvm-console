// Command amt-kvm-console is a web console and session broker for Intel AMT
// KVM and PiKVM-compatible IP-KVMs.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/jmiller0/amt-kvm-console/internal/audit"
	"github.com/jmiller0/amt-kvm-console/internal/broker"
	"github.com/jmiller0/amt-kvm-console/internal/config"
	"github.com/jmiller0/amt-kvm-console/internal/web"
	"github.com/jmiller0/amt-kvm-console/ui"
)

var version = "dev"

func main() {
	cfgPath := flag.String("config", "/config/config.yaml", "configuration file")
	showVersion := flag.Bool("version", false, "print version and exit")
	health := flag.String("healthcheck", "", "GET this URL, exit 0 on HTTP 200 (for container health checks)")
	flag.Parse()
	if *showVersion {
		fmt.Println(version)
		return
	}
	if *health != "" {
		c := &http.Client{Timeout: 5 * time.Second}
		resp, err := c.Get(*health)
		if err != nil || resp.StatusCode != http.StatusOK {
			os.Exit(1)
		}
		return
	}
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo})))
	if err := run(*cfgPath); err != nil {
		slog.Error("fatal", "err", err)
		os.Exit(1)
	}
}

func run(cfgPath string) error {
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		return err
	}
	log, err := audit.Open(filepath.Join(cfg.DataDir, "audit.jsonl"))
	if err != nil {
		return err
	}
	b := broker.New(cfg, log)
	srv := web.New(b, cfg.AdminPassword, cfg.AgentToken, ui.Static(), version)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go b.PollPower(ctx)

	hs := &http.Server{Addr: cfg.Listen, Handler: srv.Handler(), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		shut, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		hs.Shutdown(shut)
	}()
	slog.Info("listening", "addr", cfg.Listen, "hosts", len(cfg.Hosts), "version", version)
	log.Add("system", "", "start", version, "ok")
	if err := hs.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

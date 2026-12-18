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
	"strings"
	"syscall"
	"time"
)

type config struct {
	natsURL, natsCA, natsCert, natsKey string
	stream                             string
	rules                              string
	project, topic, subscription       string
	listen                             string
	claudeModel                        string
	paperlessURL                       string
	dryRun                             bool
	workers                            int
	resync, rewatch                    time.Duration
}

func main() {
	var c config
	flag.StringVar(&c.natsURL, "nats-url", "tls://nats.nats.svc:4222", "NATS server")
	flag.StringVar(&c.natsCA, "nats-ca", "/etc/nats-ca/ca.crt", "CA bundle")
	flag.StringVar(&c.natsCert, "nats-cert", "/etc/nats-client/tls.crt", "client certificate")
	flag.StringVar(&c.natsKey, "nats-key", "/etc/nats-client/tls.key", "client key")
	flag.StringVar(&c.stream, "stream", "MAIL", "stream holding history state and decisions")
	flag.StringVar(&c.rules, "rules", "/etc/mail-triage/rules.yaml", "label rules")
	flag.StringVar(&c.project, "gcp-project", env("GCP_PROJECT"), "Google Cloud project holding the Pub/Sub topic")
	flag.StringVar(&c.topic, "topic", "gmail-inbox", "Pub/Sub topic Gmail publishes to")
	flag.StringVar(&c.subscription, "subscription", "mail-triage", "Pub/Sub pull subscription on the topic")
	flag.StringVar(&c.listen, "listen", ":8080", "health and metrics endpoint")
	flag.StringVar(&c.claudeModel, "claude-model", "anthropic/claude-sonnet-5.5", "OpenRouter model that reviews escalations; empty turns the review off")
	flag.StringVar(&c.paperlessURL, "paperless-url", "http://paperless-paperless-ngx.paperless:8000", "Paperless API")
	flag.BoolVar(&c.dryRun, "dry-run", true, "decide and record, but change nothing in Gmail")
	flag.IntVar(&c.workers, "workers", 4, "emails triaged at once")
	flag.DurationVar(&c.resync, "resync", 15*time.Minute, "sync this often even without a notification")
	flag.DurationVar(&c.rewatch, "rewatch", 24*time.Hour, "renew the Gmail watch this often; it expires after 7 days")
	flag.Parse()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, c); err != nil && !errors.Is(err, context.Canceled) {
		slog.Error("exiting", "err", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, c config) error {
	if c.workers < 1 {
		return errors.New("-workers must be at least 1")
	}
	if c.project == "" {
		return errors.New("no Google Cloud project: set -gcp-project or GCP_PROJECT")
	}
	rules, err := loadRules(c.rules)
	if err != nil {
		return fmt.Errorf("rules: %w", err)
	}
	g, err := newGoogle(ctx)
	if err != nil {
		return err
	}
	if err := g.checkCannotSend(ctx); err != nil {
		return err
	}
	jev, err := newJev()
	if err != nil {
		return err
	}
	var claude *claudeClient
	if c.claudeModel != "" {
		if claude, err = newClaude(c.claudeModel); err != nil {
			return err
		}
	}
	var paperless *paperlessClient
	if rules.Paperless != nil {
		if paperless, err = newPaperless(c.paperlessURL); err != nil {
			slog.Warn("paperless filing is off", "err", err)
			rules.Paperless = nil
		}
	}
	st, err := openStore(ctx, c)
	if err != nil {
		return err
	}
	defer st.close()

	t := &triager{cfg: c, rules: rules, g: g, jev: jev, claude: claude, paperless: paperless, st: st}
	go serve(c.listen, st)
	slog.Info("starting", "dry_run", c.dryRun, "labels", len(rules.Labels), "claude", c.claudeModel, "paperless", rules.Paperless != nil)
	return t.loop(ctx)
}

func serve(addr string, st *store) {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		if !st.nc.IsConnected() {
			http.Error(w, st.nc.Status().String(), http.StatusServiceUnavailable)
			return
		}
		fmt.Fprintln(w, "ok")
	})
	mux.HandleFunc("/metrics", metrics.write)
	srv := &http.Server{Addr: addr, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	if err := srv.ListenAndServe(); err != nil {
		slog.Error("http endpoint", "err", err)
		os.Exit(1)
	}
}

// Values pasted into 1Password often carry a trailing newline, which breaks resource names.
func env(name string) string { return strings.TrimSpace(os.Getenv(name)) }

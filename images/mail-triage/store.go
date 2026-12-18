package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

const (
	historySubject   = "mail.state.history"
	paperlessSubject = "mail.state.paperless"
)

type store struct {
	nc     *nats.Conn
	js     jetstream.JetStream
	stream jetstream.Stream
}

func openStore(ctx context.Context, c config) (*store, error) {
	pem, err := os.ReadFile(c.natsCA)
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("no certificates in %s", c.natsCA)
	}
	cert, err := tls.LoadX509KeyPair(c.natsCert, c.natsKey)
	if err != nil {
		return nil, err
	}
	nc, err := nats.Connect(c.natsURL,
		nats.Name("mail-triage"),
		nats.Secure(&tls.Config{RootCAs: pool, Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}),
		nats.MaxReconnects(-1),
		nats.DisconnectErrHandler(func(_ *nats.Conn, err error) { slog.Warn("nats disconnected", "err", err) }),
		nats.ReconnectHandler(func(*nats.Conn) { slog.Info("nats reconnected") }),
	)
	if err != nil {
		return nil, err
	}
	js, err := jetstream.New(nc)
	if err != nil {
		nc.Close()
		return nil, err
	}
	s, err := js.Stream(ctx, c.stream)
	if err != nil {
		nc.Close()
		return nil, fmt.Errorf("stream %s: %w", c.stream, err)
	}
	return &store{nc: nc, js: js, stream: s}, nil
}

func (s *store) close() { s.nc.Drain() }

func (s *store) cursor(ctx context.Context, subject string) (string, error) {
	m, err := s.stream.GetLastMsgForSubject(ctx, subject)
	if errors.Is(err, jetstream.ErrMsgNotFound) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return string(m.Data), nil
}

func (s *store) setCursor(ctx context.Context, subject, id string) error {
	_, err := s.js.Publish(ctx, subject, []byte(id))
	return err
}

type decision struct {
	ID      string  `json:"id"`
	From    string  `json:"from"`
	Subject string  `json:"subject"`
	DryRun  bool    `json:"dry_run"`
	Model   string  `json:"model,omitempty"`
	Cost    float64 `json:"cost,omitempty"`
	verdict
}

func (s *store) publish(ctx context.Context, subject string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = s.js.Publish(ctx, subject, b)
	return err
}

func (s *store) record(ctx context.Context, d decision) error {
	if err := s.publish(ctx, "mail.decision."+d.ID, d); err != nil {
		return err
	}
	if d.Escalate {
		return s.publish(ctx, "mail.escalate."+d.ID, d)
	}
	return nil
}

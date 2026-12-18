package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"

	"github.com/nats-io/nats.go/jetstream"
)

const claudeBodyLimit = 20000

var errPermanent = errors.New("permanent")

func (s *store) escalations(ctx context.Context) (jetstream.Consumer, error) {
	return s.stream.CreateOrUpdateConsumer(ctx, jetstream.ConsumerConfig{
		Durable:       "claude",
		FilterSubject: "mail.escalate.>",
		AckPolicy:     jetstream.AckExplicitPolicy,
		AckWait:       5 * time.Minute,
		MaxDeliver:    5,
	})
}

func (t *triager) fetchEscalations(ctx context.Context, c jetstream.Consumer, out chan<- jetstream.Msg) {
	for ctx.Err() == nil {
		batch, err := c.Fetch(1, jetstream.FetchMaxWait(30*time.Second))
		if err != nil {
			metrics.fail("escalate_fetch")
			slog.Warn("fetching escalations", "err", err)
			sleep(ctx, 30*time.Second)
			continue
		}
		for m := range batch.Messages() {
			select {
			case out <- m:
			case <-ctx.Done():
				return
			}
		}
	}
}

func (t *triager) handleEscalation(ctx context.Context, m jetstream.Msg) {
	var d decision
	err := json.Unmarshal(m.Data(), &d)
	if err != nil {
		err = fmt.Errorf("%w: %v", errPermanent, err)
	} else {
		err = t.escalate(ctx, d)
	}
	switch {
	case err == nil:
		m.Ack()
	case errors.Is(err, errPermanent):
		metrics.fail("escalate")
		slog.Error("escalation dropped", "subject", m.Subject(), "err", err)
		m.Term()
	default:
		metrics.fail("escalate")
		slog.Warn("escalation will be retried", "subject", m.Subject(), "err", err)
		m.NakWithDelay(2 * time.Minute)
	}
}

type reviewRecord struct {
	ID      string   `json:"id"`
	From    string   `json:"from"`
	Subject string   `json:"subject"`
	Was     string   `json:"was"`
	DryRun  bool     `json:"dry_run"`
	Model   string   `json:"model"`
	Cost    float64  `json:"cost"`
	Applied []string `json:"applied,omitempty"`
	review
}

func (t *triager) escalate(ctx context.Context, d decision) error {
	if d.DryRun && !t.cfg.dryRun {
		return nil
	}
	msg, err := t.g.message(ctx, d.ID)
	if isStatus(err, 404) {
		return nil
	}
	if err != nil {
		return err
	}
	e := parseLimit(msg, claudeBodyLimit)
	cur, ok := t.filedAs(e)
	if !ok || cur != d.Label {
		return nil
	}

	rv, cost, err := t.claude.review(ctx, t.rules, e, t.trips())
	if err != nil {
		var se *apiError
		if errors.As(err, &se) && se.Status >= 400 && se.Status < 500 && se.Status != 429 {
			return fmt.Errorf("%w: %v", errPermanent, err)
		}
		return err
	}
	add, remove, err := t.reviewChanges(ctx, e, d.Label, rv)
	if err != nil {
		return err
	}
	if !t.cfg.dryRun && (len(add) > 0 || len(remove) > 0) {
		if err := t.g.modify(ctx, d.ID, add, remove); err != nil {
			return fmt.Errorf("modify: %w", err)
		}
	}
	metrics.decided(rv.Label, "claude", cost)
	slog.Info("reviewed", "id", d.ID, "from", e.Address, "was", d.Label, "label", rv.Label, "trip", rv.Trip,
		"applied", len(add)+len(remove) > 0, "dry_run", t.cfg.dryRun, "reason", rv.Reason)
	rec := reviewRecord{ID: d.ID, From: e.From, Subject: e.Subject, Was: d.Label, DryRun: t.cfg.dryRun,
		Model: t.claude.model, Cost: cost, Applied: add, review: rv}
	if err := t.st.publish(ctx, "mail.claude."+d.ID, rec); err != nil {
		slog.Warn("recording review", "id", d.ID, "err", err)
	}
	return nil
}

// Re-checked at review time so a refiling by hand since the verdict is never overwritten.
func (t *triager) filedAs(e email) (string, bool) {
	if !e.has("INBOX") {
		return "", false
	}
	main := noLabel
	for _, id := range e.Labels {
		n := t.names[id]
		switch {
		case strings.HasPrefix(n, tripParent+"/"):
			return "", false
		case t.rules.label(n) != nil:
			if main != noLabel {
				return "", false
			}
			main = n
		}
	}
	return main, true
}

func (t *triager) trips() []string {
	var out []string
	for n := range t.ids {
		if strings.HasPrefix(n, tripParent+"/") {
			out = append(out, n)
		}
	}
	sort.Strings(out)
	return out
}

func (t *triager) reviewChanges(ctx context.Context, e email, was string, rv review) (add, remove []string, err error) {
	switch {
	case was == noLabel && rv.Label != noLabel:
		l := t.rules.label(rv.Label)
		add, remove = t.changes(e, verdict{Label: rv.Label, MarkRead: l.MarkRead && l.KeepUnreadWhen == ""})
	case was == tripParent && rv.Label == tripParent:
	default:
		return nil, nil, nil
	}
	if rv.Trip == "" {
		return add, remove, nil
	}
	id, err := t.tripLabel(ctx, rv.Trip)
	if err != nil {
		return nil, nil, err
	}
	if id != "" {
		add = append(add, id)
	}
	return add, remove, nil
}

func (t *triager) tripLabel(ctx context.Context, name string) (string, error) {
	for n, id := range t.ids {
		if strings.EqualFold(n, name) {
			return id, nil
		}
	}
	if t.cfg.dryRun {
		return "", nil
	}
	id, err := t.g.createLabel(ctx, name)
	if isStatus(err, 403) {
		return "", fmt.Errorf("%w: creating %q needs gmail.labels in the delegation allowlist: %v", errPermanent, name, err)
	}
	if err != nil {
		if lerr := t.loadLabels(ctx); lerr == nil {
			for n, existing := range t.ids {
				if strings.EqualFold(n, name) {
					return existing, nil
				}
			}
		}
		return "", fmt.Errorf("creating label %q: %w", name, err)
	}
	slog.Info("created trip label", "name", name)
	t.ids[name], t.names[id] = id, name
	return id, nil
}

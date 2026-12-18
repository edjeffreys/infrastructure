package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"time"

	"github.com/nats-io/nats.go/jetstream"
)

type triager struct {
	cfg       config
	rules     *rules
	g         *google
	jev       *jevClient
	claude    *claudeClient
	paperless *paperlessClient
	st        *store
	ids       map[string]string
	names     map[string]string
	cursor    string
}

func (t *triager) sub() string {
	return "projects/" + t.cfg.project + "/subscriptions/" + t.cfg.subscription
}

func (t *triager) loop(ctx context.Context) error {
	if err := t.loadLabels(ctx); err != nil {
		return err
	}
	if t.rules.Paperless != nil {
		if err := t.ensurePaperlessLabels(ctx); err != nil {
			return err
		}
	}
	w, err := t.watch(ctx)
	if err != nil {
		return err
	}
	if t.cursor, err = t.st.history(ctx); err != nil {
		return fmt.Errorf("reading history cursor: %w", err)
	}
	if t.cursor == "" {
		slog.Info("no history cursor; starting from now", "history_id", w.HistoryID)
		t.cursor = w.HistoryID
		if err := t.st.setHistory(ctx, t.cursor); err != nil {
			return err
		}
	}

	batches := make(chan []pulled)
	go t.pull(ctx, batches)
	escalated := make(chan jetstream.Msg)
	if t.claude != nil {
		c, err := t.st.escalations(ctx)
		if err != nil {
			return fmt.Errorf("escalation consumer: %w", err)
		}
		go t.fetchEscalations(ctx, c, escalated)
	}
	resync, rewatch := time.NewTicker(t.cfg.resync), time.NewTicker(t.cfg.rewatch)
	defer resync.Stop()
	defer rewatch.Stop()

	t.syncAndLog(ctx)
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case msgs := <-batches:
			if !t.syncAndLog(ctx) {
				time.Sleep(30 * time.Second)
				continue
			}
			if err := t.g.ack(ctx, t.sub(), msgs); err != nil {
				slog.Warn("pubsub ack", "err", err)
			}
		case m := <-escalated:
			t.handleEscalation(ctx, m)
		case <-resync.C:
			t.syncAndLog(ctx)
		case <-rewatch.C:
			if _, err := t.watch(ctx); err != nil {
				metrics.fail("watch")
				slog.Error("renewing watch", "err", err)
			}
		}
	}
}

func (t *triager) pull(ctx context.Context, out chan<- []pulled) {
	for ctx.Err() == nil {
		msgs, err := t.g.pull(ctx, t.sub())
		switch {
		case err != nil:
			metrics.fail("pull")
			slog.Warn("pubsub pull", "err", err)
			sleep(ctx, 30*time.Second)
		case len(msgs) == 0:
			sleep(ctx, 2*time.Second)
		default:
			select {
			case out <- msgs:
			case <-ctx.Done():
			}
		}
	}
}

func sleep(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}

func (t *triager) watch(ctx context.Context) (watchResponse, error) {
	labels := []string{"INBOX"}
	if t.rules.Paperless != nil {
		labels = append(labels, t.ids[t.rules.Paperless.Label])
	}
	w, err := t.g.watch(ctx, "projects/"+t.cfg.project+"/topics/"+t.cfg.topic, labels)
	if err != nil {
		return w, fmt.Errorf("gmail watch: %w", err)
	}
	if ms, err := strconv.ParseInt(w.Expiration, 10, 64); err == nil {
		metrics.setWatchExpiry(time.UnixMilli(ms))
	}
	slog.Info("gmail watch renewed", "expires", w.Expiration)
	return w, nil
}

func (t *triager) loadLabels(ctx context.Context) error {
	ids, err := t.g.labels(ctx)
	if err != nil {
		return fmt.Errorf("listing labels: %w", err)
	}
	for _, l := range t.rules.Labels {
		if ids[l.Name] == "" {
			return fmt.Errorf("label %q from the rules does not exist in Gmail", l.Name)
		}
	}
	t.ids, t.names = ids, make(map[string]string, len(ids))
	for n, id := range ids {
		t.names[id] = n
	}
	return nil
}

func (t *triager) syncAndLog(ctx context.Context) bool {
	if err := t.sync(ctx); err != nil {
		metrics.fail("sync")
		slog.Error("sync", "err", err)
		return false
	}
	metrics.synced()
	return true
}

func (t *triager) sync(ctx context.Context) error {
	ids, latest, err := t.g.added(ctx, t.cursor)
	if isStatus(err, 404) {
		cur, err := t.g.currentHistory(ctx)
		if err != nil {
			return err
		}
		slog.Warn("history cursor expired; mail since it is left for the scheduled routine", "from", t.cursor, "to", cur)
		t.cursor = cur
		return t.st.setHistory(ctx, cur)
	}
	if err != nil {
		return fmt.Errorf("gmail history: %w", err)
	}
	for _, id := range ids {
		if err := t.process(ctx, id); err != nil {
			return fmt.Errorf("message %s: %w", id, err)
		}
	}
	if t.rules.Paperless != nil {
		pl, err := t.syncPaperless(ctx, t.cursor)
		if err != nil {
			return err
		}
		latest = laterHistory(latest, pl)
	}
	if latest != t.cursor {
		if err := t.st.setHistory(ctx, latest); err != nil {
			return err
		}
		t.cursor = latest
	}
	return nil
}

func (t *triager) process(ctx context.Context, id string) error {
	m, err := t.g.message(ctx, id)
	if isStatus(err, 404) {
		return nil
	}
	if err != nil {
		return err
	}
	e := parse(m)
	if !e.has("INBOX") || e.has("SENT") || e.has("DRAFT") {
		return nil
	}
	for _, l := range e.Labels {
		if t.rules.managed(t.names[l]) {
			return nil
		}
	}

	static := t.rules.static(e)
	a, err := t.jev.ask(ctx, t.rules, e)
	if err != nil {
		var se *apiError
		if errors.As(err, &se) && se.Status >= 400 && se.Status < 500 && se.Status != 429 {
			metrics.fail("jev_rejected")
			slog.Error("jev rejected the message; leaving it for the routine", "id", id, "err", err)
			return nil
		}
		return err
	}
	v := t.rules.decide(static, a)
	add, remove := t.changes(e, v)
	if !t.cfg.dryRun && (len(add) > 0 || len(remove) > 0) {
		if err := t.g.modify(ctx, id, add, remove); err != nil {
			return fmt.Errorf("modify: %w", err)
		}
	}
	metrics.decided(v.Label, v.Source, a.Cost)
	slog.Info("triaged", "id", id, "from", e.Address, "label", v.Label, "source", v.Source,
		"p", v.Probability, "mark_read", v.MarkRead, "dry_run", t.cfg.dryRun, "model", a.Model)
	d := decision{ID: id, From: e.From, Subject: e.Subject, DryRun: t.cfg.dryRun, Model: a.Model, Cost: a.Cost, verdict: v}
	if err := t.st.record(ctx, d); err != nil {
		slog.Warn("recording decision", "id", id, "err", err)
	}
	return nil
}

func (t *triager) changes(e email, v verdict) (add, remove []string) {
	if v.Paperless {
		add = append(add, t.ids[t.rules.Paperless.Label])
	}
	if v.Label == noLabel {
		return add, nil
	}
	l := t.rules.label(v.Label)
	add = append(add, t.ids[l.Name])
	if tab, ok := tabLabels[l.Tab]; ok {
		if !e.has(tab) {
			add = append(add, tab)
		}
		for c := range tabs {
			if c != tab && e.has(c) {
				remove = append(remove, c)
			}
		}
	}
	if v.MarkRead && e.has("UNREAD") {
		remove = append(remove, "UNREAD")
	}
	return add, remove
}

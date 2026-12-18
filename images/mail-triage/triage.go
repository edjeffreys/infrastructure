package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"cloud.google.com/go/pubsub/v2"
	"github.com/nats-io/nats.go/jetstream"
	"golang.org/x/sync/errgroup"
	"google.golang.org/api/option"
)

type triager struct {
	cfg       config
	rules     *rules
	g         *google
	jev       *jevClient
	claude    *claudeClient
	paperless *paperlessClient
	st        *store

	labelMu sync.RWMutex
	ids     map[string]string
	names   map[string]string
}

func (t *triager) labelID(name string) string {
	t.labelMu.RLock()
	defer t.labelMu.RUnlock()
	return t.ids[name]
}

func (t *triager) labelName(id string) string {
	t.labelMu.RLock()
	defer t.labelMu.RUnlock()
	return t.names[id]
}

func (t *triager) setLabel(name, id string) {
	t.labelMu.Lock()
	defer t.labelMu.Unlock()
	if t.names == nil {
		t.names = map[string]string{}
	}
	t.ids[name], t.names[id] = id, name
}

func (t *triager) findLabel(name string) (string, bool) {
	t.labelMu.RLock()
	defer t.labelMu.RUnlock()
	for n, id := range t.ids {
		if strings.EqualFold(n, name) {
			return id, true
		}
	}
	return "", false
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
	inbox, err := t.openCursor(ctx, historySubject, w.HistoryID)
	if err != nil {
		return err
	}
	syncers := []*syncer{newSyncer("sync", func(ctx context.Context) error {
		return t.follow(ctx, inbox, t.g.added, t.triageAll)
	})}
	if t.rules.Paperless != nil {
		// Filing used to share the triage cursor, so a first run carries on from it.
		filer, err := t.openCursor(ctx, paperlessSubject, inbox.id)
		if err != nil {
			return err
		}
		label := t.labelID(t.rules.Paperless.Label)
		syncers = append(syncers, newSyncer("paperless", func(ctx context.Context) error {
			return t.follow(ctx, filer, func(ctx context.Context, start string) ([]string, string, error) {
				return t.g.labelled(ctx, start, label)
			}, t.fileAll)
		}))
	}
	var escalations jetstream.Consumer
	if t.claude != nil {
		if escalations, err = t.st.escalations(ctx); err != nil {
			return fmt.Errorf("escalation consumer: %w", err)
		}
	}
	ps, err := pubsub.NewClient(ctx, t.cfg.project, option.WithTokenSource(t.g.pubsub))
	if err != nil {
		return fmt.Errorf("pubsub client: %w", err)
	}
	defer ps.Close()

	var wg sync.WaitGroup
	for _, s := range syncers {
		wg.Go(func() { s.run(ctx, t.cfg.resync) })
	}
	if escalations != nil {
		wg.Go(func() { t.reviewEscalations(ctx, escalations) })
	}
	wg.Go(func() { t.receive(ctx, ps.Subscriber(t.sub()), syncers) })
	defer wg.Wait()

	rewatch := time.NewTicker(t.cfg.rewatch)
	defer rewatch.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-rewatch.C:
			if _, err := t.watch(ctx); err != nil {
				metrics.fail("watch")
				slog.Error("renewing watch", "err", err)
			}
		}
	}
}

func (t *triager) receive(ctx context.Context, sub *pubsub.Subscriber, syncers []*syncer) {
	for {
		err := sub.Receive(ctx, func(ctx context.Context, m *pubsub.Message) {
			// Triage first, so the filer's sync already sees any Paperless label triage added.
			for _, s := range syncers {
				if s.kick(ctx) != nil {
					m.Nack()
					return
				}
			}
			m.Ack()
		})
		if ctx.Err() != nil {
			return
		}
		metrics.fail("pull")
		slog.Warn("pubsub receive", "err", err)
		sleep(ctx, 30*time.Second)
	}
}

// One worker per history cursor. Each sync reads everything since its cursor, so one sync
// answers every notification that queued while the previous one ran.
type syncer struct {
	stage   string
	sync    func(context.Context) error
	kicks   chan chan error
	backoff time.Duration
}

func newSyncer(stage string, sync func(context.Context) error) *syncer {
	metrics.expectSync(stage)
	return &syncer{stage: stage, sync: sync, kicks: make(chan chan error), backoff: 30 * time.Second}
}

func (s *syncer) run(ctx context.Context, every time.Duration) {
	tick := time.NewTicker(every)
	defer tick.Stop()
	s.once(ctx, nil)
	for {
		var waiting []chan error
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		case w := <-s.kicks:
			waiting = append(waiting, w)
		}
		for queued := true; queued; {
			select {
			case w := <-s.kicks:
				waiting = append(waiting, w)
			default:
				queued = false
			}
		}
		s.once(ctx, waiting)
	}
}

func (s *syncer) once(ctx context.Context, waiting []chan error) {
	err := s.sync(ctx)
	if err != nil {
		metrics.fail(s.stage)
		slog.Error(s.stage, "err", err)
		sleep(ctx, s.backoff)
	} else {
		metrics.synced(s.stage)
	}
	for _, w := range waiting {
		w <- err
	}
}

func (s *syncer) kick(ctx context.Context) error {
	done := make(chan error, 1)
	select {
	case s.kicks <- done:
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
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
		labels = append(labels, t.labelID(t.rules.Paperless.Label))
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
	names := make(map[string]string, len(ids))
	for n, id := range ids {
		names[id] = n
	}
	t.labelMu.Lock()
	defer t.labelMu.Unlock()
	t.ids, t.names = ids, names
	return nil
}

type cursor struct {
	subject, id string
}

func (t *triager) openCursor(ctx context.Context, subject, start string) (*cursor, error) {
	id, err := t.st.cursor(ctx, subject)
	if err != nil {
		return nil, fmt.Errorf("reading cursor %s: %w", subject, err)
	}
	if id == "" {
		slog.Info("no history cursor; starting from now", "cursor", subject, "history_id", start)
		id = start
		if err := t.st.setCursor(ctx, subject, id); err != nil {
			return nil, err
		}
	}
	return &cursor{subject: subject, id: id}, nil
}

func (t *triager) follow(ctx context.Context, c *cursor, list func(context.Context, string) ([]string, string, error),
	handle func(context.Context, []string) error) error {
	ids, latest, err := list(ctx, c.id)
	if isStatus(err, 404) {
		cur, err := t.g.currentHistory(ctx)
		if err != nil {
			return err
		}
		slog.Warn("history cursor expired; mail since it is left for the scheduled routine", "cursor", c.subject, "from", c.id, "to", cur)
		c.id = cur
		return t.st.setCursor(ctx, c.subject, cur)
	}
	if err != nil {
		return fmt.Errorf("gmail history: %w", err)
	}
	if err := handle(ctx, ids); err != nil {
		return err
	}
	if latest != c.id {
		if err := t.st.setCursor(ctx, c.subject, latest); err != nil {
			return err
		}
		c.id = latest
	}
	return nil
}

func (t *triager) triageAll(ctx context.Context, ids []string) error {
	g, ctx := errgroup.WithContext(ctx)
	g.SetLimit(t.cfg.workers)
	for _, id := range ids {
		g.Go(func() error {
			if err := t.process(ctx, id); err != nil {
				return fmt.Errorf("message %s: %w", id, err)
			}
			return nil
		})
	}
	return g.Wait()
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
		if t.rules.managed(t.labelName(l)) {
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
		add = append(add, t.labelID(t.rules.Paperless.Label))
	}
	if v.Label == noLabel {
		return add, nil
	}
	l := t.rules.label(v.Label)
	add = append(add, t.labelID(l.Name))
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

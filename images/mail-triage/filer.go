package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path"
	"strings"
	"time"
)

const consumeWait = 30 * time.Second

type filedPDF struct {
	Filename string `json:"filename"`
	OK       bool   `json:"ok"`
	Outcome  string `json:"outcome"`
}

type paperlessRecord struct {
	ID      string     `json:"id"`
	From    string     `json:"from"`
	Subject string     `json:"subject"`
	DryRun  bool       `json:"dry_run"`
	Result  string     `json:"result"`
	Tags    []string   `json:"tags,omitempty"`
	PDFs    []filedPDF `json:"pdfs"`
}

func (t *triager) ensurePaperlessLabels(ctx context.Context) error {
	pl := t.rules.Paperless
	for _, name := range []string{pl.Label, pl.Filed, pl.Failed} {
		if t.labelID(name) != "" {
			continue
		}
		if _, err := t.createGmailLabel(ctx, name); err != nil {
			return fmt.Errorf("creating Gmail label %q: %w", name, err)
		}
	}
	return nil
}

func (t *triager) createGmailLabel(ctx context.Context, name string) (string, error) {
	id, err := t.g.createLabel(ctx, name)
	if err != nil {
		return "", err
	}
	t.setLabel(name, id)
	slog.Info("created label", "name", name)
	return id, nil
}

func (t *triager) fileAll(ctx context.Context, ids []string) error {
	for _, id := range ids {
		if err := t.file(ctx, id); err != nil {
			return fmt.Errorf("filing %s: %w", id, err)
		}
	}
	return nil
}

func (t *triager) file(ctx context.Context, id string) error {
	pl := t.rules.Paperless
	msg, err := t.g.message(ctx, id)
	if isStatus(err, 404) {
		return nil
	}
	if err != nil {
		return err
	}
	e := parse(msg)
	if !e.has(t.labelID(pl.Label)) {
		return nil
	}
	if len(e.pdfs) == 0 {
		slog.Info("paperless: no PDF on the email; ignoring", "id", id, "subject", e.Subject)
		return nil
	}

	tags := append([]string{}, pl.Tags...)
	for _, l := range e.Labels {
		if n := t.labelName(l); t.rules.label(n) != nil {
			tags = append(tags, n)
		}
	}
	rec := paperlessRecord{ID: id, From: e.From, Subject: e.Subject, DryRun: t.cfg.dryRun, Tags: tags}
	if t.cfg.dryRun {
		for _, a := range e.pdfs {
			rec.PDFs = append(rec.PDFs, filedPDF{Filename: a.Filename, Outcome: "dry run"})
		}
		rec.Result = "dry run"
		t.recordPaperless(ctx, rec)
		return nil
	}

	if err := t.paperless.loadTags(ctx); err != nil {
		return fmt.Errorf("paperless tags: %w", err)
	}
	failed := false
	for _, a := range e.pdfs {
		ok, outcome, err := t.upload(ctx, id, e, a, tags)
		if err != nil {
			var se *apiError
			if !errors.As(err, &se) || se.Status >= 500 || se.Status == 429 {
				return err
			}
			ok, outcome = false, err.Error()
		}
		failed = failed || !ok
		rec.PDFs = append(rec.PDFs, filedPDF{Filename: a.Filename, OK: ok, Outcome: outcome})
		slog.Info("paperless", "id", id, "pdf", a.Filename, "ok", ok, "outcome", outcome)
	}
	rec.Result = pl.Filed
	if failed {
		rec.Result = pl.Failed
	}
	if err := t.g.modify(ctx, id, []string{t.labelID(rec.Result)}, []string{t.labelID(pl.Label)}); err != nil {
		return fmt.Errorf("modify: %w", err)
	}
	metrics.decided(rec.Result, "filer", 0)
	t.recordPaperless(ctx, rec)
	return nil
}

func (t *triager) upload(ctx context.Context, id string, e email, a pdf, tags []string) (bool, string, error) {
	var data []byte
	var err error
	if a.AttachmentID != "" {
		data, err = t.g.attachment(ctx, id, a.AttachmentID)
	} else {
		data, err = decodeBytes(a.Inline)
	}
	if err != nil {
		return false, "", fmt.Errorf("fetching %s: %w", a.Filename, err)
	}
	if !isPDF(data) {
		return true, "skipped: not a PDF", nil
	}
	title := strings.TrimSuffix(a.Filename, path.Ext(a.Filename))
	task, err := t.paperless.upload(ctx, a.Filename, data, title, e.Date8601, t.paperless.tagIDs(tags))
	if err != nil {
		return false, "", err
	}
	return t.paperless.outcome(ctx, task, consumeWait)
}

// Senders label other files application/pdf (an Apple Wallet .pkpass, for one), and Paperless
// rejects them. The PDF spec lets the header sit anywhere in the first 1024 bytes.
func isPDF(data []byte) bool {
	return bytes.Contains(data[:min(len(data), 1024)], []byte("%PDF-"))
}

func (t *triager) recordPaperless(ctx context.Context, rec paperlessRecord) {
	if err := t.st.publish(ctx, "mail.paperless."+rec.ID, rec); err != nil {
		slog.Warn("recording paperless result", "id", rec.ID, "err", err)
	}
}

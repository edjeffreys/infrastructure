package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"
)

const paperlessRules = testRules + `
paperless:
  label: Paperless
  filed: Paperless/Filed
  failed: Paperless/Failed
  keep_when: Is it worth archiving?
  tags: [Email]
`

func TestPaperlessClient(t *testing.T) {
	var got struct {
		title, created, file string
		tags                 []string
		auth                 string
	}
	status := "SUCCESS"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got.auth = r.Header.Get("Authorization")
		switch r.URL.Path {
		case "/api/tags/":
			json.NewEncoder(w).Encode(map[string]any{"next": nil, "results": []map[string]any{{"id": 3, "name": "Bills"}, {"id": 7, "name": "email"}}})
		case "/api/documents/post_document/":
			if err := r.ParseMultipartForm(1 << 20); err != nil {
				t.Fatal(err)
			}
			f, _, _ := r.FormFile("document")
			b, _ := io.ReadAll(f)
			got.file, got.title, got.created, got.tags = string(b), r.FormValue("title"), r.FormValue("created"), r.Form["tags"]
			json.NewEncoder(w).Encode("task-1")
		case "/api/tasks/":
			json.NewEncoder(w).Encode([]map[string]string{{"status": status, "result": "Not consuming invoice.pdf: It is a duplicate of invoice (#12)."}})
		}
	}))
	defer srv.Close()
	t.Setenv("PAPERLESS_TOKEN", " secret\n")
	p, err := newPaperless(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := p.loadTags(ctx); err != nil {
		t.Fatal(err)
	}
	ids := p.tagIDs([]string{"bills", "Email", "Bills", "Missing"})
	if !slices.Equal(ids, []int{3, 7}) {
		t.Errorf("tag ids: %v", ids)
	}
	task, err := p.upload(ctx, "invoice.pdf", []byte("%PDF"), "invoice", "2026-12-18", ids)
	if err != nil || task != "task-1" {
		t.Fatalf("upload: %q %v", task, err)
	}
	if got.auth != "Token secret" || got.file != "%PDF" || got.title != "invoice" || got.created != "2026-12-18" || !slices.Equal(got.tags, []string{"3", "7"}) {
		t.Errorf("upload sent %+v", got)
	}
	for _, c := range []struct {
		status string
		ok     bool
		reason string
	}{{"SUCCESS", true, "filed"}, {"FAILURE", true, "already in Paperless"}, {"PENDING", true, "queued"}} {
		status = c.status
		ok, reason, err := p.outcome(ctx, task, 0)
		if err != nil || ok != c.ok || reason != c.reason {
			t.Errorf("%s: got %v %q %v", c.status, ok, reason, err)
		}
	}
}

func TestPaperlessFailureNotDuplicate(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"results": []map[string]string{{"status": "FAILURE", "result": "Unsupported mime type"}}})
	}))
	defer srv.Close()
	t.Setenv("PAPERLESS_TOKEN", "x")
	p, _ := newPaperless(srv.URL)
	ok, reason, err := p.outcome(context.Background(), "t", time.Second)
	if err != nil || ok || reason != "Unsupported mime type" {
		t.Errorf("got %v %q %v", ok, reason, err)
	}
}

func TestPaperlessDecision(t *testing.T) {
	r := mustRules(t, paperlessRules)
	if r.Paperless.SkipBelow != 0.3 {
		t.Errorf("default skip_below: %v", r.Paperless.SkipBelow)
	}
	e := email{PDFs: []string{"terms.pdf", "invoice.pdf"}}
	q := r.questions(e)
	if q["paperless_1"].Type != "noul" || q["paperless_2"].Type != "" {
		t.Errorf("one question per PDF: %v", q)
	}
	for _, c := range []struct {
		name string
		p    []float64
		want bool
	}{
		{"one keeper", []float64{0.05, 0.9}, true},
		{"unsure counts as yes", []float64{0.4}, true},
		{"confident no", []float64{0.1, 0.2}, false},
		{"no pdfs", nil, false},
	} {
		v := r.decide(nil, answers{Choice: map[string]float64{noLabel: 0.9}, Paperless: c.p})
		if v.Paperless != c.want {
			t.Errorf("%s: paperless %v", c.name, v.Paperless)
		}
	}

	tr := &triager{rules: r, ids: map[string]string{"Paperless": "L_p", "Orders": "L_o"}}
	add, _ := tr.changes(email{Labels: []string{"INBOX"}}, verdict{Label: noLabel, Paperless: true})
	if !slices.Equal(add, []string{"L_p"}) {
		t.Errorf("a person's email with a keeper PDF still gets Paperless: %v", add)
	}
	add, _ = tr.changes(email{Labels: []string{"INBOX", "CATEGORY_UPDATES"}}, verdict{Label: "Orders", Paperless: true})
	if !slices.Equal(add, []string{"L_p", "L_o"}) {
		t.Errorf("orders with a receipt: %v", add)
	}
}

func TestIsPDF(t *testing.T) {
	for _, c := range []struct {
		name string
		data []byte
		want bool
	}{
		{"pdf", []byte("%PDF-1.7\n..."), true},
		{"header after junk", append(make([]byte, 500), []byte("%PDF-1.4")...), true},
		{"pkpass labelled application/pdf", []byte("PK\x03\x04pass.json"), false},
		{"empty", nil, false},
	} {
		if got := isPDF(c.data); got != c.want {
			t.Errorf("%s: got %v", c.name, got)
		}
	}
}

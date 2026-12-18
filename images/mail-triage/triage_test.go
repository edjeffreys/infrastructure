package main

import (
	"encoding/base64"
	"errors"
	"io/fs"
	"os"
	"slices"
	"testing"

	"gopkg.in/yaml.v3"
)

const testRules = `
threshold: 0.8
none: a person
managed_prefixes: ["Holidays/"]
labels:
  - {name: Holidays, describe: travel, tab: updates, escalate: true}
  - {name: Accounts, describe: security, tab: keep}
  - name: Clutter
    describe: marketing
    tab: promotions
    mark_read: true
    threshold: 0.9
    gmail_tab: [Promotions]
    from: [openrouter.ai, marketing@crm.paybyphone.com]
    subject: [how did we do]
  - {name: Orders, describe: receipts, tab: updates, from: [paybyphone.com]}
  - {name: Dev, describe: dev, tab: updates, mark_read: true, keep_unread_when: "security?", from: [github.com]}
`

func mustRules(t *testing.T, s string) *rules {
	t.Helper()
	r, err := parseRules([]byte(s))
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestDeployedRulesParse(t *testing.T) {
	b, err := os.ReadFile("../../kubernetes/mail-triage/rules.yaml")
	if errors.Is(err, fs.ErrNotExist) {
		t.Skip("not in a repository checkout")
	}
	if err != nil {
		t.Fatal(err)
	}
	var cm struct {
		Data map[string]string `yaml:"data"`
	}
	if err := yaml.Unmarshal(b, &cm); err != nil {
		t.Fatal(err)
	}
	r := mustRules(t, cm.Data["rules.yaml"])
	if got := r.static(email{Address: "shipment-tracking@amazon.co.uk"}); got == nil || got.Name != "Deliveries" {
		t.Errorf("amazon tracking: got %v", got)
	}
	if got := r.static(email{Address: "marketing@crm.paybyphone.com"}); got == nil || got.Name != "Clutter" {
		t.Errorf("paybyphone marketing: got %v", got)
	}
	if got := r.static(email{Address: "receipts@paybyphone.com"}); got == nil || got.Name != "Orders" {
		t.Errorf("paybyphone receipt: got %v", got)
	}
}

func TestParseRulesRejects(t *testing.T) {
	for name, s := range map[string]string{
		"no labels":     "threshold: 0.8\n",
		"duplicate":     "labels: [{name: A, describe: x}, {name: A, describe: y}]\n",
		"reserved name": "labels: [{name: none, describe: x}]\n",
		"bad tab":       "labels: [{name: A, describe: x, tab: social}]\n",
		"unknown field": "labels: [{name: A, describe: x, mark_unread: true}]\n",
	} {
		if _, err := parseRules([]byte(s)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestStatic(t *testing.T) {
	r := mustRules(t, testRules)
	for _, c := range []struct {
		e    email
		want string
	}{
		{email{Address: "news@openrouter.ai"}, "Clutter"},
		{email{Address: "x@mail.openrouter.ai"}, "Clutter"},
		{email{Address: "x@notopenrouter.ai"}, ""},
		{email{Address: "marketing@crm.paybyphone.com"}, "Clutter"},
		{email{Address: "receipts@paybyphone.com"}, "Orders"},
		{email{Address: "a@b.com", Subject: "How did we do?"}, "Clutter"},
		{email{Address: "a@b.com", GmailTab: "Promotions"}, "Clutter"},
		{email{Address: "noreply@github.com"}, "Dev"},
		{email{Address: "friend@gmail.com"}, ""},
	} {
		got := ""
		if l := r.static(c.e); l != nil {
			got = l.Name
		}
		if got != c.want {
			t.Errorf("%s %q: got %q, want %q", c.e.Address, c.e.Subject, got, c.want)
		}
	}
}

func TestDecide(t *testing.T) {
	r := mustRules(t, testRules)
	clutter, dev := r.label("Clutter"), r.label("Dev")
	for _, c := range []struct {
		name     string
		static   *labelRule
		a        answers
		label    string
		source   string
		markRead bool
	}{
		{"rule agrees", clutter, answers{Choice: map[string]float64{"Clutter": 0.95}}, "Clutter", "rule", true},
		{"rule beats lower-ranked jev", clutter, answers{Choice: map[string]float64{"Orders": 0.9}}, "Clutter", "rule", true},
		{"higher-ranked jev beats rule", clutter, answers{Choice: map[string]float64{"Accounts": 0.85}}, "Accounts", "jev", false},
		{"unsure higher-ranked jev loses", clutter, answers{Choice: map[string]float64{"Accounts": 0.6}}, "Clutter", "rule", true},
		{"jev none keeps rule", clutter, answers{Choice: map[string]float64{noLabel: 0.99}}, "Clutter", "rule", true},
		{"jev alone", nil, answers{Choice: map[string]float64{"Orders": 0.85}}, "Orders", "jev", false},
		{"jev below label threshold", nil, answers{Choice: map[string]float64{"Clutter": 0.85}}, noLabel, "none", false},
		{"jev person", nil, answers{Choice: map[string]float64{noLabel: 0.9}}, noLabel, "none", false},
		{"dev routine mail read", dev, answers{Choice: map[string]float64{"Dev": 0.9}, KeepUnread: map[string]float64{"Dev": 0.05}}, "Dev", "rule", true},
		{"dev security stays unread", dev, answers{Choice: map[string]float64{"Dev": 0.9}, KeepUnread: map[string]float64{"Dev": 0.4}}, "Dev", "rule", false},
	} {
		v := r.decide(c.static, c.a)
		if v.Label != c.label || v.Source != c.source || v.MarkRead != c.markRead {
			t.Errorf("%s: got %s/%s read=%v, want %s/%s read=%v", c.name, v.Label, v.Source, v.MarkRead, c.label, c.source, c.markRead)
		}
	}
}

func TestEscalate(t *testing.T) {
	r := mustRules(t, testRules)
	for _, c := range []struct {
		name string
		a    answers
		want bool
	}{
		{"escalating label", answers{Choice: map[string]float64{"Holidays": 0.9}}, true},
		{"ordinary label", answers{Choice: map[string]float64{"Orders": 0.9}}, false},
		{"unsure", answers{Choice: map[string]float64{"Orders": 0.5, noLabel: 0.4}}, true},
		{"confident person", answers{Choice: map[string]float64{noLabel: 0.95}}, false},
	} {
		if v := r.decide(nil, c.a); v.Escalate != c.want {
			t.Errorf("%s: escalate %v", c.name, v.Escalate)
		}
	}
}

func TestManaged(t *testing.T) {
	r := mustRules(t, testRules)
	for name, want := range map[string]bool{"Clutter": true, "Holidays/2026-12 Billund": true, "Solent": false, "": false} {
		if r.managed(name) != want {
			t.Errorf("%q: got %v", name, !want)
		}
	}
}

func TestChanges(t *testing.T) {
	tr := &triager{rules: mustRules(t, testRules), ids: map[string]string{"Clutter": "Label_5", "Accounts": "Label_16", "Orders": "Label_6"}}
	e := email{Labels: []string{"INBOX", "UNREAD", "CATEGORY_UPDATES"}}

	add, remove := tr.changes(e, verdict{Label: "Clutter", MarkRead: true})
	if !slices.Equal(add, []string{"Label_5", "CATEGORY_PROMOTIONS"}) || !slices.Equal(remove, []string{"CATEGORY_UPDATES", "UNREAD"}) {
		t.Errorf("clutter: add %v remove %v", add, remove)
	}
	add, remove = tr.changes(e, verdict{Label: "Accounts"})
	if !slices.Equal(add, []string{"Label_16"}) || remove != nil {
		t.Errorf("accounts keeps tab and read state: add %v remove %v", add, remove)
	}
	add, remove = tr.changes(e, verdict{Label: "Orders"})
	if !slices.Equal(add, []string{"Label_6"}) || remove != nil {
		t.Errorf("orders already in updates: add %v remove %v", add, remove)
	}
	if add, remove := tr.changes(e, verdict{Label: noLabel}); add != nil || remove != nil {
		t.Errorf("none: add %v remove %v", add, remove)
	}
}

func TestQuestionsKeepRankOrder(t *testing.T) {
	q := mustRules(t, testRules).questions(email{})
	b, err := q["label"].Criteria.(ordered).MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	want := `{"Holidays":"Rank 1. travel","Accounts":"Rank 2. security","Clutter":"Rank 3. marketing","Orders":"Rank 4. receipts","Dev":"Rank 5. dev","none":"a person"}`
	if string(b) != want {
		t.Errorf("got %s", b)
	}
	if q["keep_unread_4"].Type != "noul" {
		t.Errorf("no keep_unread question for Dev: %v", q)
	}
}

func TestParseAnswers(t *testing.T) {
	r := mustRules(t, testRules)
	a, err := parseAnswers(r, email{}, []byte(`{"model":"typesafe/jev-1.14","answers":{
		"label":{"type":"choice","choice":"Dev","probabilities":{"Dev":0.9,"none":0.1}},
		"keep_unread_4":{"type":"noul","noul":0.12}},"usage":{"cost":0.0003}}`))
	if err != nil {
		t.Fatal(err)
	}
	if best, p := a.best(); best != "Dev" || p != 0.9 || a.KeepUnread["Dev"] != 0.12 || a.Cost != 0.0003 {
		t.Errorf("got %+v", a)
	}
	if _, err := parseAnswers(r, email{}, []byte(`{"answers":{"label":{"probabilities":{"Dev":1}}}}`)); err == nil {
		t.Error("missing keep_unread answer accepted")
	}
}

func TestParseMessage(t *testing.T) {
	enc := func(s string) string { return base64.URLEncoding.EncodeToString([]byte(s)) }
	m := &gmailMessage{ID: "m1", LabelIDs: []string{"INBOX", "CATEGORY_PROMOTIONS"}, Payload: gmailPart{
		MimeType: "multipart/alternative",
		Headers: []struct {
			Name  string `json:"name"`
			Value string `json:"value"`
		}{{"From", `"Shop" <News@Shop.Example>`}, {"Subject", "Sale"}, {"List-Unsubscribe", "<mailto:x>"}},
		Parts: []gmailPart{{MimeType: "text/html", Body: gmailBody{Data: enc("<style>p{}</style><p>50% off&nbsp;today</p>")}},
			{MimeType: "application/octet-stream", Filename: "Invoice-2026-12.PDF", Body: gmailBody{AttachmentID: "att1"}},
			{MimeType: "image/png", Filename: "logo.png", Body: gmailBody{AttachmentID: "att2"}}},
	}}
	e := parse(m)
	if len(e.pdfs) != 1 || e.pdfs[0].AttachmentID != "att1" || !slices.Equal(e.PDFs, []string{"Invoice-2026-12.PDF"}) {
		t.Errorf("pdfs: got %+v", e.pdfs)
	}
	if e.Address != "news@shop.example" || e.domain() != "shop.example" || e.GmailTab != "Promotions" || !e.Bulk || e.Body != "50% off today" {
		t.Errorf("got %+v", e)
	}
}

func TestSendRefusal(t *testing.T) {
	scope := &apiError{Status: 403, Body: `{"error":{"code":403,"message":"Request had insufficient authentication scopes.","status":"PERMISSION_DENIED"}}`}
	disabled := &apiError{Status: 403, Body: `{"error":{"code":403,"message":"Gmail API has not been used in project 1 before or it is disabled."}}`}
	accepted := &apiError{Status: 400, Body: `{"error":{"code":400,"message":"Recipient address required"}}`}
	if err := sendRefusal(scope); err != nil {
		t.Errorf("scope refusal rejected: %v", err)
	}
	for name, err := range map[string]error{"api disabled": disabled, "send allowed": accepted, "accepted": nil, "token failure": errors.New("oauth2: unauthorized_client")} {
		if sendRefusal(err) == nil {
			t.Errorf("%s: treated as proof the token cannot send", name)
		}
	}
}

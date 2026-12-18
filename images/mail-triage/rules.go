package main

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"gopkg.in/yaml.v3"
)

type labelRule struct {
	Name           string   `yaml:"name"`
	Describe       string   `yaml:"describe"`
	MarkRead       bool     `yaml:"mark_read"`
	KeepUnreadWhen string   `yaml:"keep_unread_when"`
	Escalate       bool     `yaml:"escalate"`
	Tab            string   `yaml:"tab"`
	Threshold      float64  `yaml:"threshold"`
	From           []string `yaml:"from"`
	Subject        []string `yaml:"subject"`
	GmailTab       []string `yaml:"gmail_tab"`
}

type paperlessRule struct {
	Label     string   `yaml:"label"`
	Filed     string   `yaml:"filed"`
	Failed    string   `yaml:"failed"`
	KeepWhen  string   `yaml:"keep_when"`
	SkipBelow float64  `yaml:"skip_below"`
	Tags      []string `yaml:"tags"`
}

type rules struct {
	Threshold       float64        `yaml:"threshold"`
	KeepUnreadBelow float64        `yaml:"keep_unread_below"`
	None            string         `yaml:"none"`
	Managed         []string       `yaml:"managed_prefixes"`
	Labels          []labelRule    `yaml:"labels"`
	Paperless       *paperlessRule `yaml:"paperless"`
}

const noLabel = "none"

var tabLabels = map[string]string{"updates": "CATEGORY_UPDATES", "promotions": "CATEGORY_PROMOTIONS", "primary": "CATEGORY_PERSONAL"}

func loadRules(path string) (*rules, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return parseRules(b)
}

func parseRules(b []byte) (*rules, error) {
	r := &rules{Threshold: 0.8, KeepUnreadBelow: 0.3}
	dec := yaml.NewDecoder(strings.NewReader(string(b)))
	dec.KnownFields(true)
	if err := dec.Decode(r); err != nil {
		return nil, err
	}
	if len(r.Labels) == 0 {
		return nil, errors.New("no labels")
	}
	if pl := r.Paperless; pl != nil {
		if pl.Label == "" || pl.Filed == "" || pl.Failed == "" || pl.KeepWhen == "" {
			return nil, errors.New("paperless: label, filed, failed and keep_when are all required")
		}
		if pl.SkipBelow == 0 {
			pl.SkipBelow = 0.3
		}
	}
	seen := map[string]bool{}
	for i := range r.Labels {
		l := &r.Labels[i]
		if l.Name == "" || l.Name == noLabel || seen[l.Name] {
			return nil, fmt.Errorf("label %d: name %q is empty, reserved or repeated", i, l.Name)
		}
		seen[l.Name] = true
		if l.Describe == "" {
			return nil, fmt.Errorf("label %s: no description", l.Name)
		}
		if _, ok := tabLabels[l.Tab]; !ok && l.Tab != "" && l.Tab != "keep" {
			return nil, fmt.Errorf("label %s: tab %q is not keep, primary, updates or promotions", l.Name, l.Tab)
		}
		if l.Threshold == 0 {
			l.Threshold = r.Threshold
		}
		for j, f := range l.From {
			l.From[j] = strings.ToLower(f)
		}
		for j, s := range l.Subject {
			l.Subject[j] = strings.ToLower(s)
		}
	}
	return r, nil
}

func (r *rules) index(name string) int {
	for i, l := range r.Labels {
		if l.Name == name {
			return i
		}
	}
	return len(r.Labels)
}

func (r *rules) label(name string) *labelRule {
	if i := r.index(name); i < len(r.Labels) {
		return &r.Labels[i]
	}
	return nil
}

func (r *rules) static(e email) *labelRule {
	subject := strings.ToLower(e.Subject)
	for i := range r.Labels {
		l := &r.Labels[i]
		for _, f := range l.From {
			if e.Address == f || e.domain() == f || strings.HasSuffix(e.domain(), "."+f) {
				return l
			}
		}
		for _, s := range l.Subject {
			if strings.Contains(subject, s) {
				return l
			}
		}
		for _, t := range l.GmailTab {
			if strings.EqualFold(e.GmailTab, t) {
				return l
			}
		}
	}
	return nil
}

type verdict struct {
	Label       string             `json:"label"`
	Source      string             `json:"source"`
	Probability float64            `json:"probability,omitempty"`
	MarkRead    bool               `json:"mark_read"`
	Choice      map[string]float64 `json:"choice,omitempty"`
	KeepUnread  float64            `json:"keep_unread,omitempty"`
	Paperless   bool               `json:"paperless,omitempty"`
	PaperlessP  []float64          `json:"paperless_p,omitempty"`
	Escalate    bool               `json:"escalate,omitempty"`
}

// Only a higher-ranked label beats a sender rule: a sign-in alert from a newsletter domain is Accounts.
func (r *rules) decide(static *labelRule, a answers) verdict {
	best, p := a.best()
	v := verdict{Label: noLabel, Source: "none", Probability: p, Choice: a.Choice, PaperlessP: a.Paperless}
	for _, pp := range a.Paperless {
		v.Paperless = v.Paperless || pp >= r.Paperless.SkipBelow
	}
	switch {
	case static != nil && !(best != noLabel && r.index(best) < r.index(static.Name) && p >= r.label(best).Threshold):
		v.Label, v.Source, v.Probability = static.Name, "rule", a.Choice[static.Name]
	case best != noLabel && p >= r.label(best).Threshold:
		v.Label, v.Source = best, "jev"
	default:
		v.Escalate = best != noLabel
		return v
	}
	l := r.label(v.Label)
	v.Escalate = l.Escalate
	v.MarkRead = l.MarkRead
	if l.KeepUnreadWhen != "" {
		v.KeepUnread = a.KeepUnread[l.Name]
		v.MarkRead = v.MarkRead && v.KeepUnread < r.KeepUnreadBelow
	}
	return v
}

func (r *rules) managed(name string) bool {
	if r.label(name) != nil {
		return true
	}
	for _, p := range r.Managed {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

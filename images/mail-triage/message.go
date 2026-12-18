package main

import (
	"encoding/base64"
	"html"
	"net/mail"
	"regexp"
	"strings"
)

const bodyLimit = 6000

type gmailPart struct {
	MimeType string `json:"mimeType"`
	Filename string `json:"filename"`
	Headers  []struct {
		Name  string `json:"name"`
		Value string `json:"value"`
	} `json:"headers"`
	Body  gmailBody   `json:"body"`
	Parts []gmailPart `json:"parts"`
}

type gmailBody struct {
	Data         string `json:"data"`
	AttachmentID string `json:"attachmentId"`
	Size         int    `json:"size"`
}

type gmailMessage struct {
	ID       string    `json:"id"`
	ThreadID string    `json:"threadId"`
	LabelIDs []string  `json:"labelIds"`
	Snippet  string    `json:"snippet"`
	Payload  gmailPart `json:"payload"`
}

type email struct {
	ID       string   `json:"-"`
	Labels   []string `json:"-"`
	From     string   `json:"from"`
	Address  string   `json:"-"`
	ReplyTo  string   `json:"reply_to,omitempty"`
	To       string   `json:"to,omitempty"`
	Subject  string   `json:"subject"`
	Date     string   `json:"date,omitempty"`
	GmailTab string   `json:"gmail_tab"`
	Bulk     bool     `json:"bulk_mail"`
	Body     string   `json:"body"`
	PDFs     []string `json:"pdf_attachments,omitempty"`
	Date8601 string   `json:"-"`
	pdfs     []pdf
}

type pdf struct {
	Filename     string
	AttachmentID string
	Inline       string
}

var tabs = map[string]string{
	"CATEGORY_PERSONAL":   "Primary",
	"CATEGORY_SOCIAL":     "Social",
	"CATEGORY_PROMOTIONS": "Promotions",
	"CATEGORY_UPDATES":    "Updates",
	"CATEGORY_FORUMS":     "Forums",
}

func parse(m *gmailMessage) email { return parseLimit(m, bodyLimit) }

func parseLimit(m *gmailMessage, limit int) email {
	e := email{ID: m.ID, Labels: m.LabelIDs, GmailTab: "Primary"}
	for _, h := range m.Payload.Headers {
		switch strings.ToLower(h.Name) {
		case "from":
			e.From = h.Value
		case "reply-to":
			e.ReplyTo = h.Value
		case "to":
			e.To = h.Value
		case "subject":
			e.Subject = h.Value
		case "date":
			e.Date = h.Value
		case "list-unsubscribe", "list-id":
			e.Bulk = true
		case "precedence":
			v := strings.ToLower(h.Value)
			e.Bulk = e.Bulk || v == "bulk" || v == "list"
		}
	}
	if a, err := mail.ParseAddress(e.From); err == nil {
		e.Address = strings.ToLower(a.Address)
	} else {
		e.Address = strings.ToLower(strings.Trim(e.From, "<> "))
	}
	for _, l := range m.LabelIDs {
		if t, ok := tabs[l]; ok {
			e.GmailTab = t
		}
	}
	e.pdfs = findPDFs(m.Payload)
	for _, a := range e.pdfs {
		e.PDFs = append(e.PDFs, a.Filename)
	}
	if t, err := mail.ParseDate(e.Date); err == nil {
		e.Date8601 = t.Format("2006-01-02")
	}
	plain, htm := findText(m.Payload)
	switch {
	case plain != "":
		e.Body = plain
	case htm != "":
		e.Body = stripHTML(htm)
	default:
		e.Body = m.Snippet
	}
	e.Body = truncate(strings.Join(strings.Fields(e.Body), " "), limit)
	return e
}

func findText(p gmailPart) (plain, htm string) {
	switch p.MimeType {
	case "text/plain":
		return decode(p.Body.Data), ""
	case "text/html":
		return "", decode(p.Body.Data)
	}
	for _, c := range p.Parts {
		cp, ch := findText(c)
		if plain == "" {
			plain = cp
		}
		if htm == "" {
			htm = ch
		}
	}
	return plain, htm
}

func findPDFs(p gmailPart) []pdf {
	var out []pdf
	name := strings.ToLower(p.Filename)
	if p.Filename != "" && (p.MimeType == "application/pdf" || strings.HasSuffix(name, ".pdf")) {
		out = append(out, pdf{Filename: p.Filename, AttachmentID: p.Body.AttachmentID, Inline: p.Body.Data})
	}
	for _, c := range p.Parts {
		out = append(out, findPDFs(c)...)
	}
	return out
}

func decode(s string) string {
	b, _ := decodeBytes(s)
	return string(b)
}

func decodeBytes(s string) ([]byte, error) {
	b, err := base64.URLEncoding.DecodeString(s)
	if err != nil {
		return base64.RawURLEncoding.DecodeString(s)
	}
	return b, nil
}

var (
	invisible = regexp.MustCompile(`(?is)<(style|script|head)\b.*?</(style|script|head)>`)
	tags      = regexp.MustCompile(`(?s)<[^>]*>`)
)

func stripHTML(s string) string {
	s = invisible.ReplaceAllString(s, " ")
	s = tags.ReplaceAllString(s, " ")
	return html.UnescapeString(s)
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + " …"
}

func (e email) has(id string) bool {
	for _, l := range e.Labels {
		if l == id {
			return true
		}
	}
	return false
}

func (e email) domain() string {
	_, d, _ := strings.Cut(e.Address, "@")
	return d
}

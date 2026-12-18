package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/jwt"
)

var (
	// Neither can send. The delegation allowlist in the Workspace admin console is what enforces it.
	gmailScopes  = []string{"https://www.googleapis.com/auth/gmail.readonly", "https://www.googleapis.com/auth/gmail.modify.restricted"}
	pubsubScopes = []string{"https://www.googleapis.com/auth/pubsub"}
	// Its own token, so an allowlist without it breaks only trip filing, not the service.
	labelScopes = []string{"https://www.googleapis.com/auth/gmail.labels"}
)

const (
	gmailAPI  = "https://gmail.googleapis.com/gmail/v1/users/me"
	pubsubAPI = "https://pubsub.googleapis.com/v1"
)

type google struct {
	gmail, pubsub, labeller *http.Client
}

func newGoogle(ctx context.Context) (*google, error) {
	user := env("GMAIL_USER")
	var key struct {
		ClientEmail  string `json:"client_email"`
		PrivateKey   string `json:"private_key"`
		PrivateKeyID string `json:"private_key_id"`
		TokenURI     string `json:"token_uri"`
	}
	if err := json.Unmarshal([]byte(env("GOOGLE_SERVICE_ACCOUNT_KEY")), &key); err != nil || key.ClientEmail == "" || key.PrivateKey == "" {
		return nil, errors.New("GOOGLE_SERVICE_ACCOUNT_KEY must hold the service account's JSON key")
	}
	if user == "" {
		return nil, errors.New("GMAIL_USER is not set")
	}
	if key.TokenURI == "" {
		key.TokenURI = "https://oauth2.googleapis.com/token"
	}
	ctx = context.WithValue(ctx, oauth2.HTTPClient, &http.Client{Timeout: 30 * time.Second})
	conf := func(scopes []string, subject string) *http.Client {
		c := (&jwt.Config{Email: key.ClientEmail, PrivateKey: []byte(key.PrivateKey), PrivateKeyID: key.PrivateKeyID,
			TokenURL: key.TokenURI, Scopes: scopes, Subject: subject}).Client(ctx)
		c.Timeout = 100 * time.Second
		return c
	}
	return &google{gmail: conf(gmailScopes, user), pubsub: conf(pubsubScopes, ""), labeller: conf(labelScopes, user)}, nil
}

type apiError struct {
	Status int
	Body   string
}

func (e *apiError) Error() string { return fmt.Sprintf("HTTP %d: %s", e.Status, e.Body) }

func call(ctx context.Context, client *http.Client, method, u string, body, out any) error {
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, r)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode >= 300 {
		return &apiError{Status: resp.StatusCode, Body: string(bytes.TrimSpace(b[:min(len(b), 500)]))}
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(b, out)
}

func isStatus(err error, status int) bool {
	var e *apiError
	return errors.As(err, &e) && e.Status == status
}

type watchResponse struct {
	HistoryID  string `json:"historyId"`
	Expiration string `json:"expiration"`
}

func (g *google) watch(ctx context.Context, topic string, labelIDs []string) (watchResponse, error) {
	var w watchResponse
	err := call(ctx, g.gmail, http.MethodPost, gmailAPI+"/watch", map[string]any{
		"topicName":           topic,
		"labelIds":            labelIDs,
		"labelFilterBehavior": "INCLUDE",
	}, &w)
	return w, err
}

type label struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

func (g *google) labels(ctx context.Context) (map[string]string, error) {
	var r struct {
		Labels []label `json:"labels"`
	}
	if err := call(ctx, g.gmail, http.MethodGet, gmailAPI+"/labels", nil, &r); err != nil {
		return nil, err
	}
	m := make(map[string]string, len(r.Labels))
	for _, l := range r.Labels {
		m[l.Name] = l.ID
	}
	return m, nil
}

func (g *google) added(ctx context.Context, start string) ([]string, string, error) {
	return g.history(ctx, start, "messageAdded", "INBOX")
}

func (g *google) labelled(ctx context.Context, start, labelID string) ([]string, string, error) {
	return g.history(ctx, start, "labelAdded", labelID)
}

type historyMessage struct {
	Message struct {
		ID string `json:"id"`
	} `json:"message"`
	LabelIDs []string `json:"labelIds"`
}

func (g *google) history(ctx context.Context, start, kind, labelID string) ([]string, string, error) {
	var ids []string
	seen := map[string]bool{}
	page, latest := "", start
	for {
		q := url.Values{"startHistoryId": {start}, "historyTypes": {kind}, "labelId": {labelID}}
		if page != "" {
			q.Set("pageToken", page)
		}
		var r struct {
			History []struct {
				MessagesAdded []historyMessage `json:"messagesAdded"`
				LabelsAdded   []historyMessage `json:"labelsAdded"`
			} `json:"history"`
			HistoryID     string `json:"historyId"`
			NextPageToken string `json:"nextPageToken"`
		}
		if err := call(ctx, g.gmail, http.MethodGet, gmailAPI+"/history?"+q.Encode(), nil, &r); err != nil {
			return nil, start, err
		}
		for _, h := range r.History {
			for _, m := range h.MessagesAdded {
				if !seen[m.Message.ID] {
					seen[m.Message.ID] = true
					ids = append(ids, m.Message.ID)
				}
			}
			for _, m := range h.LabelsAdded {
				if !seen[m.Message.ID] && slices.Contains(m.LabelIDs, labelID) {
					seen[m.Message.ID] = true
					ids = append(ids, m.Message.ID)
				}
			}
		}
		if r.HistoryID != "" {
			latest = r.HistoryID
		}
		if r.NextPageToken == "" {
			return ids, latest, nil
		}
		page = r.NextPageToken
	}
}

func (g *google) attachment(ctx context.Context, msgID, attID string) ([]byte, error) {
	var r struct {
		Data string `json:"data"`
	}
	if err := call(ctx, g.gmail, http.MethodGet, gmailAPI+"/messages/"+url.PathEscape(msgID)+"/attachments/"+url.PathEscape(attID), nil, &r); err != nil {
		return nil, err
	}
	return decodeBytes(r.Data)
}

func (g *google) currentHistory(ctx context.Context) (string, error) {
	var p struct {
		HistoryID string `json:"historyId"`
	}
	err := call(ctx, g.gmail, http.MethodGet, gmailAPI+"/profile", nil, &p)
	return p.HistoryID, err
}

func (g *google) createLabel(ctx context.Context, name string) (string, error) {
	var l label
	err := call(ctx, g.labeller, http.MethodPost, gmailAPI+"/labels",
		map[string]string{"name": name, "labelListVisibility": "labelShow", "messageListVisibility": "show"}, &l)
	return l.ID, err
}

func (g *google) message(ctx context.Context, id string) (*gmailMessage, error) {
	var m gmailMessage
	err := call(ctx, g.gmail, http.MethodGet, gmailAPI+"/messages/"+url.PathEscape(id)+"?format=full", nil, &m)
	return &m, err
}

func (g *google) modify(ctx context.Context, id string, add, remove []string) error {
	return call(ctx, g.gmail, http.MethodPost, gmailAPI+"/messages/"+url.PathEscape(id)+"/modify",
		map[string][]string{"addLabelIds": add, "removeLabelIds": remove}, nil)
}

type pulled struct {
	AckID string `json:"ackId"`
}

func (g *google) pull(ctx context.Context, sub string) ([]pulled, error) {
	var r struct {
		ReceivedMessages []pulled `json:"receivedMessages"`
	}
	err := call(ctx, g.pubsub, http.MethodPost, pubsubAPI+"/"+sub+":pull", map[string]int{"maxMessages": 100}, &r)
	return r.ReceivedMessages, err
}

func (g *google) ack(ctx context.Context, sub string, msgs []pulled) error {
	ids := make([]string, len(msgs))
	for i, m := range msgs {
		ids[i] = m.AckID
	}
	return call(ctx, g.pubsub, http.MethodPost, pubsubAPI+"/"+sub+":acknowledge", map[string][]string{"ackIds": ids}, nil)
}

func (g *google) checkCannotSend(ctx context.Context) error {
	return sendRefusal(call(ctx, g.gmail, http.MethodPost, gmailAPI+"/messages/send", map[string]string{}, nil))
}

// A disabled Gmail API also answers 403, so only a scope refusal proves the token cannot send.
func sendRefusal(err error) error {
	var e *apiError
	switch {
	case errors.As(err, &e) && e.Status == http.StatusForbidden && scopeRefusal(e.Body):
		return nil
	case err == nil:
		return errors.New("the Gmail token can send mail: an empty send was accepted")
	case !errors.As(err, new(*apiError)):
		return fmt.Errorf("getting a Gmail token: %w", err)
	default:
		return fmt.Errorf("could not prove the Gmail token cannot send: an empty send got %w, not a scope refusal. Check the delegation allowlist and that the Gmail API is enabled", err)
	}
}

func scopeRefusal(body string) bool {
	for _, s := range []string{"ACCESS_TOKEN_SCOPE_INSUFFICIENT", "insufficientPermissions", "insufficient authentication scopes"} {
		if strings.Contains(body, s) {
			return true
		}
	}
	return false
}

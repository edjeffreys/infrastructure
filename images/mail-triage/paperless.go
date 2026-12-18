package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"strconv"
	"strings"
	"time"
)

type paperlessClient struct {
	base, token string
	http        *http.Client
	tags        map[string]int
}

func newPaperless(base string) (*paperlessClient, error) {
	token := env("PAPERLESS_TOKEN")
	if token == "" {
		return nil, errors.New("PAPERLESS_TOKEN is not set")
	}
	return &paperlessClient{base: strings.TrimRight(base, "/"), token: token, http: &http.Client{Timeout: 120 * time.Second}}, nil
}

func (p *paperlessClient) do(ctx context.Context, method, path, contentType string, body io.Reader, out any) error {
	u := path
	if !strings.HasPrefix(u, "http") {
		u = p.base + path
	}
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Token "+p.token)
	req.Header.Set("Accept", "application/json")
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := p.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode >= 300 {
		return fmt.Errorf("paperless: %w", &apiError{Status: resp.StatusCode, Body: string(bytes.TrimSpace(b[:min(len(b), 500)]))})
	}
	return json.Unmarshal(b, out)
}

func (p *paperlessClient) loadTags(ctx context.Context) error {
	tags := map[string]int{}
	next := "/api/tags/?page_size=100"
	for next != "" {
		var r struct {
			Next    string `json:"next"`
			Results []struct {
				ID   int    `json:"id"`
				Name string `json:"name"`
			} `json:"results"`
		}
		if err := p.do(ctx, http.MethodGet, next, "", nil, &r); err != nil {
			return err
		}
		for _, t := range r.Results {
			tags[strings.ToLower(t.Name)] = t.ID
		}
		next = r.Next
	}
	p.tags = tags
	return nil
}

func (p *paperlessClient) tagIDs(names []string) []int {
	var ids []int
	seen := map[int]bool{}
	for _, n := range names {
		if id, ok := p.tags[strings.ToLower(n)]; ok && !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	return ids
}

func (p *paperlessClient) upload(ctx context.Context, filename string, data []byte, title, created string, tags []int) (string, error) {
	var b bytes.Buffer
	w := multipart.NewWriter(&b)
	f, err := w.CreateFormFile("document", filename)
	if err != nil {
		return "", err
	}
	if _, err := f.Write(data); err != nil {
		return "", err
	}
	fields := [][2]string{{"title", title}}
	if created != "" {
		fields = append(fields, [2]string{"created", created})
	}
	for _, t := range tags {
		fields = append(fields, [2]string{"tags", strconv.Itoa(t)})
	}
	for _, kv := range fields {
		if err := w.WriteField(kv[0], kv[1]); err != nil {
			return "", err
		}
	}
	if err := w.Close(); err != nil {
		return "", err
	}
	var task string
	err = p.do(ctx, http.MethodPost, "/api/documents/post_document/", w.FormDataContentType(), &b, &task)
	return task, err
}

type taskState struct {
	Status string `json:"status"`
	Result string `json:"result"`
}

func (p *paperlessClient) task(ctx context.Context, id string) (taskState, error) {
	var raw json.RawMessage
	if err := p.do(ctx, http.MethodGet, "/api/tasks/?task_id="+id, "", nil, &raw); err != nil {
		return taskState{}, err
	}
	var list []taskState
	if err := json.Unmarshal(raw, &list); err != nil {
		var page struct {
			Results []taskState `json:"results"`
		}
		if err := json.Unmarshal(raw, &page); err != nil {
			return taskState{}, err
		}
		list = page.Results
	}
	if len(list) == 0 {
		return taskState{Status: "PENDING"}, nil
	}
	return list[0], nil
}

// Still queued after the wait counts as filed: OCR can take minutes, and the loop must not block that long.
func (p *paperlessClient) outcome(ctx context.Context, id string, wait time.Duration) (ok bool, reason string, err error) {
	deadline := time.Now().Add(wait)
	for {
		st, err := p.task(ctx, id)
		if err != nil {
			return false, "", err
		}
		switch st.Status {
		case "SUCCESS":
			return true, "filed", nil
		case "FAILURE":
			if strings.Contains(strings.ToLower(st.Result), "duplicate") {
				return true, "already in Paperless", nil
			}
			return false, st.Result, nil
		}
		if time.Now().After(deadline) {
			return true, "queued", nil
		}
		sleep(ctx, 2*time.Second)
		if ctx.Err() != nil {
			return false, "", ctx.Err()
		}
	}
}

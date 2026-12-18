package main

import (
	"fmt"
	"net/http"
	"sort"
	"sync"
	"time"
)

type registry struct {
	mu          sync.Mutex
	lastSync    map[string]time.Time
	watchExpiry time.Time
	decisions   map[[2]string]int
	failures    map[string]int
	cost        float64
}

var metrics = &registry{lastSync: map[string]time.Time{}, decisions: map[[2]string]int{}, failures: map[string]int{}}

func (r *registry) expectSync(stage string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lastSync[stage] = time.Time{}
}

func (r *registry) synced(stage string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lastSync[stage] = time.Now()
}

// The oldest stage's, so MailTriageStale fires when any one of them stalls.
func (r *registry) oldestSync() time.Time {
	var oldest time.Time
	for _, t := range r.lastSync {
		if t.IsZero() {
			return t
		}
		if oldest.IsZero() || t.Before(oldest) {
			oldest = t
		}
	}
	return oldest
}

func (r *registry) setWatchExpiry(t time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.watchExpiry = t
}

func (r *registry) decided(label, source string, cost float64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.decisions[[2]string{label, source}]++
	r.cost += cost
}

func (r *registry) fail(stage string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.failures[stage]++
}

func (r *registry) write(w http.ResponseWriter, _ *http.Request) {
	r.mu.Lock()
	defer r.mu.Unlock()
	w.Header().Set("Content-Type", "text/plain; version=0.0.4")
	if last := r.oldestSync(); !last.IsZero() {
		fmt.Fprintf(w, "# TYPE mail_triage_last_sync_timestamp_seconds gauge\nmail_triage_last_sync_timestamp_seconds %d\n", last.Unix())
	}
	if !r.watchExpiry.IsZero() {
		fmt.Fprintf(w, "# TYPE mail_triage_watch_expiry_timestamp_seconds gauge\nmail_triage_watch_expiry_timestamp_seconds %d\n", r.watchExpiry.Unix())
	}
	fmt.Fprintf(w, "# TYPE mail_triage_jev_cost_usd_total counter\nmail_triage_jev_cost_usd_total %g\n", r.cost)

	fmt.Fprintln(w, "# TYPE mail_triage_decisions_total counter")
	keys := make([][2]string, 0, len(r.decisions))
	for k := range r.decisions {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i][0]+keys[i][1] < keys[j][0]+keys[j][1] })
	for _, k := range keys {
		fmt.Fprintf(w, "mail_triage_decisions_total{label=%q,source=%q} %d\n", k[0], k[1], r.decisions[k])
	}

	fmt.Fprintln(w, "# TYPE mail_triage_failures_total counter")
	stages := make([]string, 0, len(r.failures))
	for s := range r.failures {
		stages = append(stages, s)
	}
	sort.Strings(stages)
	for _, s := range stages {
		fmt.Fprintf(w, "mail_triage_failures_total{stage=%q} %d\n", s, r.failures[s])
	}
}

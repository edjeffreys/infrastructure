package main

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestSyncerCoalescesKicks(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var runs atomic.Int32
	started, release := make(chan struct{}, 10), make(chan struct{})
	s := newSyncer("test", func(context.Context) error {
		runs.Add(1)
		started <- struct{}{}
		<-release
		return nil
	})
	go s.run(ctx, time.Hour)

	<-started
	var wg sync.WaitGroup
	for range 5 {
		wg.Go(func() {
			if err := s.kick(ctx); err != nil {
				t.Errorf("kick: %v", err)
			}
		})
	}
	time.Sleep(50 * time.Millisecond)
	release <- struct{}{}
	<-started
	release <- struct{}{}
	wg.Wait()
	if n := runs.Load(); n != 2 {
		t.Errorf("five kicks during the startup sync should share one more sync, got %d syncs", n)
	}
}

func TestSyncerKickReportsFailure(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	boom := errors.New("boom")
	var fail atomic.Bool
	s := newSyncer("test", func(context.Context) error {
		if fail.Load() {
			return boom
		}
		return nil
	})
	s.backoff = 0
	go s.run(ctx, time.Hour)
	if err := s.kick(ctx); err != nil {
		t.Fatalf("kick: %v", err)
	}
	fail.Store(true)
	if err := s.kick(ctx); !errors.Is(err, boom) {
		t.Errorf("a failed sync must reach the waiting notification, got %v", err)
	}
}

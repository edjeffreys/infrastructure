package main

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"cloud.google.com/go/pubsub/v2"
	"cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
	"cloud.google.com/go/pubsub/v2/pstest"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

func TestReceiveAcksOnlyAfterEverySyncerSucceeds(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	srv := pstest.NewServer()
	defer srv.Close()
	const topic, sub = "projects/p/topics/gmail-inbox", "projects/p/subscriptions/mail-triage"
	if _, err := srv.GServer.CreateTopic(ctx, &pubsubpb.Topic{Name: topic}); err != nil {
		t.Fatal(err)
	}
	if _, err := srv.GServer.CreateSubscription(ctx, &pubsubpb.Subscription{Name: sub, Topic: topic, AckDeadlineSeconds: 10}); err != nil {
		t.Fatal(err)
	}
	client, err := pubsub.NewClient(ctx, "p", option.WithEndpoint(srv.Addr), option.WithoutAuthentication(),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	var triageRuns, filerRuns atomic.Int32
	triage := newSyncer("sync", func(context.Context) error { triageRuns.Add(1); return nil })
	filer := newSyncer("paperless", func(context.Context) error {
		if filerRuns.Add(1) == 2 {
			return errors.New("paperless is down")
		}
		return nil
	})
	for _, s := range []*syncer{triage, filer} {
		s.backoff = 0
		go s.run(ctx, time.Hour)
	}
	tr := &triager{}
	go tr.receive(ctx, client.Subscriber(sub), []*syncer{triage, filer})

	id := srv.Publish(topic, []byte(`{"historyId":1}`), nil)
	deadline := time.Now().Add(10 * time.Second)
	for {
		m := srv.Message(id)
		if m.Acks > 0 {
			if m.Deliveries < 2 {
				t.Errorf("acked after %d deliveries; the failed filer sync should have nacked the first", m.Deliveries)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("never acked: %d deliveries, %d triage syncs, %d filer syncs", m.Deliveries, triageRuns.Load(), filerRuns.Load())
		}
		time.Sleep(20 * time.Millisecond)
	}
}

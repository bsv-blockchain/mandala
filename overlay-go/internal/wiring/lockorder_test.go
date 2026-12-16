package wiring

// Review Focus 3 (Q3 plan): a double-clicked deploy beside maintenance. Two
// identical deploy submits each hold their topics' shared slots (tm_mandala and
// the new token's topic), call TokenTopics.Ensure for the same token and run the
// real engine Submit on its topic, while an owner-index refold asks for that
// token's topic exclusively. Lock order under test: the quiesce guard, then the
// topics in canonical order (maintenance.Locks), then the registrar mutex; the
// exclusive section waits for both submits and never calls Ensure.

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay"

	"github.com/sirdeggen/mandala/overlay-go/internal/maintenance"
	"github.com/sirdeggen/mandala/overlay-go/internal/mandala"
	"github.com/sirdeggen/mandala/overlay-go/internal/testmongo"
)

func TestLockOrderConcurrentDeploysWithMaintenance(t *testing.T) {
	db := testmongo.DB(t, "mandala3_test_lockorder")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	eng, es := newProbeEngine(t, db, map[string]engine.TopicManager{}, nil)
	deploy := probeSource(t, 3001)
	txid := deploy.TxID().String()
	tokenID, topic := txid+"_0", mandala.TokenTopicOfTxid(txid)
	beef := atomicBEEF(t, deploy)

	factory := &countingFactory{}
	tokens := NewTokenTopics(eng, nil, false, factory.build)
	locks := maintenance.NewLocks(5 * time.Second) // a deadlock surfaces as *BusyError inside the 10 s deadline
	gate := &SubmitGate{locks: locks}

	var released atomic.Int32
	entered := make(chan struct{}, 2)
	proceed := make(chan struct{})
	results := make(chan error, 2)
	for range 2 {
		go func() {
			release, err := gate.Enter(ctx, []string{topic, mandala.MandalaTopic})
			if err != nil {
				results <- err
				return
			}
			entered <- struct{}{}
			<-proceed
			results <- func() error {
				defer func() { released.Add(1); release() }()
				ok, err := tokens.Ensure(tokenID)
				if err != nil {
					return err
				}
				if !ok {
					return errors.New("Ensure returned false")
				}
				_, err = eng.Submit(ctx, overlay.TaggedBEEF{Beef: beef, Topics: []string{topic}}, engine.SubmitModeCurrent, nil)
				return err
			}()
		}()
	}
	// Barrier: both shared slots are held before maintenance asks for the topic,
	// so writer preference cannot keep either submit out.
	for range 2 {
		select {
		case <-entered:
		case <-ctx.Done():
			t.Fatal("the submits never entered the gate")
		}
	}

	var releasesSeen atomic.Int32
	releasesSeen.Store(-1)
	exclusiveErr := make(chan error, 1)
	go func() {
		exclusiveErr <- locks.WithExclusive(ctx, []string{topic}, func(context.Context) error {
			releasesSeen.Store(released.Load())
			return nil
		})
	}()
	for !locks.Busy(topic) {
		select {
		case <-ctx.Done():
			t.Fatal("the exclusive section never started waiting")
		case <-time.After(time.Millisecond):
		}
	}
	// The queued exclusive holds back only this token's topic: a submit naming another token and tm_mandala
	// (an unrelated deploy) gets in at once.
	other, cancelOther := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancelOther()
	if release, err := gate.Enter(other, []string{mandala.TokenTopicOfTxid(strings.Repeat("9", 64)), mandala.MandalaTopic}); err != nil {
		t.Fatalf("an unrelated deploy waited for maintenance on %s: %v", topic, err)
	} else {
		release()
	}
	close(proceed)

	for range 2 {
		select {
		case err := <-results:
			if err != nil {
				t.Fatalf("deploy submit: %v", err)
			}
		case <-ctx.Done():
			t.Fatal("deadlock: a deploy submit did not finish within 10 s")
		}
	}
	select {
	case err := <-exclusiveErr:
		if err != nil {
			t.Fatalf("Exclusive: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("deadlock: the exclusive section did not finish within 10 s")
	}
	if n := releasesSeen.Load(); n != 2 {
		t.Fatalf("the exclusive section started after %d releases, want 2", n)
	}
	if n := factory.calls.Load(); n != 1 {
		t.Fatalf("factory builds = %d, want exactly 1", n)
	}
	if !tokens.Hosted(tokenID) || !eng.HasTopicManager(topic) || !eng.HasLookupService("ls_color_"+txid+"_0") {
		t.Fatal("the token topic is not registered")
	}
	if ok, err := es.DoesAppliedTransactionExist(ctx, &overlay.AppliedTransaction{Txid: deploy.TxID(), Topic: topic}); err != nil || !ok {
		t.Fatalf("applied record on %s = %v (%v), want present", topic, ok, err)
	}
}

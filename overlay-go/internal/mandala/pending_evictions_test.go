package mandala

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/sirdeggen/mandala/overlay-go/internal/testmongo"
)

func pendingStore(t *testing.T) *Store {
	t.Helper()
	return mustStore(t, testmongo.DB(t, "mandala3_test_pending_evictions"))
}

var pendT0 = time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

// Enqueue creates one entry per txid, due at once; a repeat keeps the first-seen status and schedule.
func TestEnqueuePendingEvictionIsFirstSeenWins(t *testing.T) {
	ctx := context.Background()
	s := pendingStore(t)
	tx := strings.Repeat("1", 64)
	if err := s.EnqueuePendingEviction(ctx, tx, "REJECTED", "callback", pendT0); err != nil {
		t.Fatal(err)
	}
	if err := s.EnqueuePendingEviction(ctx, tx, "DOUBLE_SPEND_ATTEMPTED", "broadcast", pendT0.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetPendingEviction(ctx, tx)
	if err != nil || got == nil {
		t.Fatalf("GetPendingEviction = %+v, %v", got, err)
	}
	// Every report bumps the version, so a worker pass that read the entry before it cannot overwrite it.
	want := PendingEviction{Txid: tx, FirstStatus: "REJECTED", Source: "callback", FirstSeenAt: pendT0, NextCheckAt: pendT0, Version: 2}
	if !reflect.DeepEqual(*got, want) {
		t.Fatalf("entry = %+v, want %+v", *got, want)
	}
}

// A new terminal report revives an entry that gave up undecided; it never touches the schedule of a decided one,
// exhausted or not (a decided entry that stopped is an operator repair, RequeueEvictedPendingEviction).
func TestEnqueuePendingEvictionRevivesOnlyAnExhaustedEntry(t *testing.T) {
	ctx := context.Background()
	s := pendingStore(t)
	ex, dec, decEx := strings.Repeat("2", 64), strings.Repeat("3", 64), strings.Repeat("4", 64)
	for _, p := range []PendingEviction{
		{Txid: ex, FirstStatus: "REJECTED", Source: "callback", FirstSeenAt: pendT0, NextCheckAt: pendT0, Attempts: 9, Exhausted: true, LastError: "gave up"},
		{Txid: dec, FirstStatus: "REJECTED", Source: "callback", FirstSeenAt: pendT0, NextCheckAt: pendT0.Add(time.Hour), Closure: []string{dec}, DecidedAt: pendT0},
		{Txid: decEx, FirstStatus: "REJECTED", Source: "callback", FirstSeenAt: pendT0, NextCheckAt: pendT0, Closure: []string{decEx}, DecidedAt: pendT0, Exhausted: true, LastError: "stopped part-way"},
	} {
		if err := s.SavePendingEviction(ctx, &p); err != nil {
			t.Fatal(err)
		}
	}
	later := pendT0.Add(24 * time.Hour)
	for _, tx := range []string{ex, dec, decEx} {
		if err := s.EnqueuePendingEviction(ctx, tx, "REJECTED", "callback", later); err != nil {
			t.Fatal(err)
		}
	}
	got, _ := s.GetPendingEviction(ctx, ex)
	if got.Exhausted || got.Attempts != 0 || !got.FirstSeenAt.Equal(later) || !got.NextCheckAt.Equal(later) || got.LastError != "" {
		t.Fatalf("revived entry = %+v, want a fresh schedule from %v", got, later)
	}
	got, _ = s.GetPendingEviction(ctx, dec)
	if !got.NextCheckAt.Equal(pendT0.Add(time.Hour)) || len(got.Closure) != 1 {
		t.Fatalf("decided entry changed: %+v", got)
	}
	got, _ = s.GetPendingEviction(ctx, decEx)
	if !got.Exhausted || !got.FirstSeenAt.Equal(pendT0) || got.LastError != "stopped part-way" {
		t.Fatalf("decided exhausted entry revived: %+v", got)
	}
}

// Worker writes are guarded on the version they read: a write (or delete) over an entry a new report has bumped since
// fails with ErrPendingEvictionChanged and changes nothing; a write that lands bumps the version in place.
func TestSavePendingEvictionIsGuardedOnTheVersionRead(t *testing.T) {
	ctx := context.Background()
	s := pendingStore(t)
	tx := strings.Repeat("5", 64)
	if err := s.EnqueuePendingEviction(ctx, tx, "REJECTED", "callback", pendT0); err != nil {
		t.Fatal(err)
	}
	read, _ := s.GetPendingEviction(ctx, tx)
	if err := s.EnqueuePendingEviction(ctx, tx, "REJECTED", "callback", pendT0.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	stale := *read
	stale.Exhausted = true
	if err := s.SavePendingEviction(ctx, &stale); !errors.Is(err, ErrPendingEvictionChanged) {
		t.Fatalf("save over a newer report = %v, want ErrPendingEvictionChanged", err)
	}
	if err := s.DeletePendingEviction(ctx, read); !errors.Is(err, ErrPendingEvictionChanged) {
		t.Fatalf("delete over a newer report = %v, want ErrPendingEvictionChanged", err)
	}
	if got, _ := s.GetPendingEviction(ctx, tx); got == nil || got.Exhausted {
		t.Fatalf("entry = %+v, want it untouched", got)
	}

	fresh, _ := s.GetPendingEviction(ctx, tx)
	v := fresh.Version
	fresh.Attempts = 3
	if err := s.SavePendingEviction(ctx, fresh); err != nil || fresh.Version != v+1 {
		t.Fatalf("save = %v, version %d; want nil and %d", err, fresh.Version, v+1)
	}
	fresh.Attempts = 4
	if err := s.SavePendingEviction(ctx, fresh); err != nil {
		t.Fatalf("a second save from the same reader = %v", err)
	}
	if err := s.DeletePendingEviction(ctx, fresh); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.GetPendingEviction(ctx, tx); got != nil {
		t.Fatalf("deleted entry still there: %+v", got)
	}
}

// The repair for an evicted transaction: its eviction steps are queued to run again, as a decided entry of its own
// (closure [txid]), due at once; an existing entry is revived and keeps its closure, or gets [txid] if it had none.
func TestRequeueEvictedPendingEviction(t *testing.T) {
	ctx := context.Background()
	s := pendingStore(t)
	fresh, stopped, undecided := strings.Repeat("6", 64), strings.Repeat("7", 64), strings.Repeat("8", 64)
	kid := strings.Repeat("9", 64)
	for _, p := range []PendingEviction{
		{Txid: stopped, FirstStatus: "REJECTED", Source: "callback", FirstSeenAt: pendT0, NextCheckAt: pendT0, Closure: []string{kid, stopped}, DecidedAt: pendT0, Exhausted: true},
		{Txid: undecided, FirstStatus: "DOUBLE_SPEND_ATTEMPTED", Source: "broadcast", FirstSeenAt: pendT0, NextCheckAt: pendT0.Add(time.Hour)},
	} {
		if err := s.SavePendingEviction(ctx, &p); err != nil {
			t.Fatal(err)
		}
	}
	later := pendT0.Add(24 * time.Hour)
	for _, tx := range []string{fresh, stopped, undecided} {
		if err := s.RequeueEvictedPendingEviction(ctx, tx, "REJECTED", "callback", later); err != nil {
			t.Fatal(err)
		}
	}
	for tx, closure := range map[string][]string{fresh: {fresh}, stopped: {kid, stopped}, undecided: {undecided}} {
		got, _ := s.GetPendingEviction(ctx, tx)
		if got == nil || got.Exhausted || !got.NextCheckAt.Equal(later) || !reflect.DeepEqual(got.Closure, closure) || got.DecidedAt.IsZero() {
			t.Fatalf("%s: entry %+v, want it due at %v with closure %v", tx[:1], got, later, closure)
		}
	}
}

// Due lists entries whose check time has come, oldest first, never an exhausted one, at most limit.
func TestDuePendingEvictions(t *testing.T) {
	ctx := context.Background()
	s := pendingStore(t)
	mk := func(c byte, next time.Duration, exhausted bool) string {
		tx := strings.Repeat(string(c), 64)
		if err := s.SavePendingEviction(ctx, &PendingEviction{Txid: tx, FirstSeenAt: pendT0, NextCheckAt: pendT0.Add(next), Exhausted: exhausted}); err != nil {
			t.Fatal(err)
		}
		return tx
	}
	a, b := mk('a', 2*time.Minute, false), mk('b', time.Minute, false)
	mk('c', 0, true)
	mk('d', time.Hour, false)
	got, err := s.DuePendingEvictions(ctx, pendT0.Add(5*time.Minute), 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Txid != b || got[1].Txid != a {
		t.Fatalf("due = %+v, want b then a", got)
	}
	if got, _ := s.DuePendingEvictions(ctx, pendT0.Add(5*time.Minute), 1); len(got) != 1 || got[0].Txid != b {
		t.Fatalf("limit 1 = %+v", got)
	}
	if err := s.DeletePendingEviction(ctx, &got[0]); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.GetPendingEviction(ctx, b); got != nil {
		t.Fatalf("deleted entry still there: %+v", got)
	}
}

// SpendersByRestore names every transaction whose restore snapshot spends an outpoint of txid, once each, sorted;
// a refused record took no effect and is left out, and an outpoint of another txid sharing a prefix is not a match.
func TestSpendersByRestore(t *testing.T) {
	ctx := context.Background()
	s := pendingStore(t)
	parent := strings.Repeat("9", 64)
	b, c, refused, other := strings.Repeat("b", 64), strings.Repeat("c", 64), strings.Repeat("d", 64), strings.Repeat("e", 64)
	for _, r := range []AdmissionRecord{
		{Txid: c, Topics: []string{admTopicA}, Restore: &RestoreSnapshot{SpentOutpoints: []string{parent + ".2", strings.Repeat("f", 64) + ".0"}}, Pending: true},
		{Txid: b, Topics: []string{admTopicA}, Restore: &RestoreSnapshot{SpentOutpoints: []string{parent + ".0"}}, Pending: true},
		{Txid: refused, Topics: []string{admTopicA}, Restore: &RestoreSnapshot{SpentOutpoints: []string{parent + ".1"}}, Pending: true},
		{Txid: other, Topics: []string{admTopicA}, Restore: &RestoreSnapshot{SpentOutpoints: []string{parent[:63] + "8.0"}}, Pending: true},
	} {
		if err := s.RecordAdmission(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.MarkRefused(ctx, Refusal{Txid: refused, Code: "ERR_SHAPE", Description: "x"}); err != nil {
		t.Fatal(err)
	}
	got, err := s.SpendersByRestore(ctx, parent)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, []string{b, c}) {
		t.Fatalf("SpendersByRestore = %v, want [b c]", got)
	}
}

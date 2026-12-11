package wiring

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// writeFile rewrites path in place (same inode); the mtime is whatever the file system gives it.
func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func listOf(keys ...string) string { return `["` + strings.Join(keys, `","`) + `"]` }

// fakeClock is a settable clock for the racy window and the backstop re-read.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) now() time.Time      { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *fakeClock) add(d time.Duration) { c.mu.Lock(); c.t = c.t.Add(d); c.mu.Unlock() }

// logSink collects the provider's log lines.
type logSink struct {
	mu    sync.Mutex
	lines []string
}

func (l *logSink) logf(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, fmt.Sprintf(format, args...))
}

func (l *logSink) all() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.lines...)
}

func mustList(t *testing.T, path string, now func() time.Time, logs *logSink) *SanctionsList {
	t.Helper()
	if logs == nil {
		logs = &logSink{}
	}
	s, err := newSanctionsList(path, now, logs.logf)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func wantScreen(t *testing.T, s *SanctionsList, key string, want bool) {
	t.Helper()
	got, err := s.IsSanctioned(context.Background(), key)
	if err != nil || got != want {
		t.Fatalf("IsSanctioned(%s…) = %v, %v; want %v", key[:8], got, err, want)
	}
}

func TestParseSanctionsList(t *testing.T) {
	notOnCurve := "02" + strings.Repeat("00", 32)
	const notArray = "SANCTIONS_LIST_FILE must be a JSON array of compressed public keys"
	cases := []struct {
		name string
		raw  string
		want []string
		err  string
	}{
		{"empty array lists nobody", "[]", nil, ""},
		{"valid", listOf(keyG, key2G), []string{keyG, key2G}, ""},
		// a merged, live-edited list: case and repeats are normalised, not refused
		{"upper case is lowercased", listOf(strings.ToUpper(keyG)), []string{keyG}, ""},
		{"duplicates collapse", listOf(keyG, strings.ToUpper(keyG), keyG), []string{keyG}, ""},
		{"empty file", "", nil, notArray},
		{"not json", "nope", nil, notArray},
		{"json null", "null", nil, notArray},
		{"json object", `{"k":"` + keyG + `"}`, nil, notArray},
		{"number element", `[1]`, nil, "SANCTIONS_LIST_FILE[0] is not a compressed public key (02/03 + 64 hex)"},
		{"uncompressed prefix", listOf(keyG, "04"+keyG[2:]), nil, "SANCTIONS_LIST_FILE[1] is not a compressed public key (02/03 + 64 hex)"},
		{"not on the curve", listOf(notOnCurve), nil, "SANCTIONS_LIST_FILE[0] is not a valid public key"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseSanctionsList([]byte(tc.raw))
			if tc.err != "" {
				if err == nil || err.Error() != tc.err {
					t.Fatalf("err = %v, want %q", err, tc.err)
				}
				return
			}
			if err != nil {
				t.Fatalf("err = %v", err)
			}
			if len(got) != len(tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
			for _, k := range tc.want {
				if !got[k] {
					t.Fatalf("got %v, missing %s", got, k)
				}
			}
		})
	}
}

func TestSanctionsListRefusesABadFileAtConstruction(t *testing.T) {
	dir := t.TempDir()
	if _, err := NewSanctionsList(filepath.Join(dir, "absent.json")); err == nil {
		t.Fatal("NewSanctionsList on a missing file: want an error")
	}
	bad := filepath.Join(dir, "bad.json")
	writeFile(t, bad, "nope")
	if _, err := NewSanctionsList(bad); err == nil || !strings.Contains(err.Error(), "SANCTIONS_LIST_FILE must be a JSON array") {
		t.Fatalf("err = %v", err)
	}
}

func TestSanctionsListScreensCaseInsensitively(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sanctions.json")
	writeFile(t, path, listOf(keyG))
	s := mustList(t, path, time.Now, nil)
	wantScreen(t, s, keyG, true)
	wantScreen(t, s, strings.ToUpper(keyG), true)
	wantScreen(t, s, key2G, false)
}

// Equal-size in-place rewrites, back to back, usually leave (inode, size, mtime) unchanged. A stat taken within the
// racy window of the file's mtime is not trusted, so every swap is seen.
func TestSanctionsListSeesEqualSizeInPlaceRewrites(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sanctions.json")
	writeFile(t, path, listOf(keyG))
	s := mustList(t, path, time.Now, nil)
	for i := 0; i < 50; i++ {
		listed, other := keyG, key2G
		if i%2 == 0 {
			listed, other = key2G, keyG
		}
		writeFile(t, path, listOf(listed))
		wantScreen(t, s, listed, true)
		wantScreen(t, s, other, false)
	}
}

// Outside the racy window an unchanged stat is trusted, but never for longer than the backstop: an in-place rewrite
// that kept (inode, size, mtime) is picked up within sanctionsRereadEvery.
func TestSanctionsListBackstopRereadsAnUnchangedStat(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sanctions.json")
	clock := &fakeClock{t: time.Now().Add(time.Hour)} // every mtime is long past: never racy
	// Load keyG, then rewrite in place with key2G and put the cached mtime back (same inode, same size), so the
	// stat the provider cached still matches however fine the file system's mtime is.
	writeFile(t, path, listOf(keyG))
	s := mustList(t, path, clock.now, nil)
	cached, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, path, listOf(key2G))
	if err := os.Chtimes(path, cached.ModTime(), cached.ModTime()); err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(cached, after) || after.Size() != cached.Size() || !after.ModTime().Equal(cached.ModTime()) {
		t.Fatal("could not stage an in-place rewrite that keeps (inode, size, mtime)")
	}
	wantScreen(t, s, keyG, true) // stat unchanged and not racy: the cached list stands until the backstop
	clock.add(sanctionsRereadEvery)
	wantScreen(t, s, key2G, true)
	wantScreen(t, s, keyG, false)
}

// The documented update: write a temp file and rename it over the list. Same size and the old mtime copied over, so
// only the new inode says it changed.
func TestSanctionsListSeesARenameWithEqualSizeAndMtime(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sanctions.json")
	writeFile(t, path, listOf(keyG))
	clock := &fakeClock{t: time.Now().Add(time.Hour)}
	s := mustList(t, path, clock.now, nil)
	wantScreen(t, s, keyG, true)

	old, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	tmp := filepath.Join(dir, "sanctions.json.tmp")
	writeFile(t, tmp, listOf(key2G))
	if err := os.Chtimes(tmp, old.ModTime(), old.ModTime()); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, path); err != nil {
		t.Fatal(err)
	}
	wantScreen(t, s, key2G, true)
	wantScreen(t, s, keyG, false)
}

// Fail closed: a file that turns malformed or disappears answers an error, never "not sanctioned", and the last good
// list is not kept. Fixing the file recovers without a restart.
func TestSanctionsListFailsClosed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sanctions.json")
	writeFile(t, path, listOf(keyG))
	s := mustList(t, path, time.Now, nil)
	ctx := context.Background()

	writeFile(t, path, `["`+keyG+`",`)
	for _, key := range []string{keyG, key2G} {
		if got, err := s.IsSanctioned(ctx, key); err == nil {
			t.Fatalf("malformed file: IsSanctioned(%s) = %v, nil; want an error", key, got)
		}
	}

	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if got, err := s.IsSanctioned(ctx, key2G); err == nil {
		t.Fatalf("missing file: IsSanctioned = %v, nil; want an error", got)
	}

	writeFile(t, path, listOf(key2G))
	wantScreen(t, s, key2G, true)
}

// Each load-state change is logged once: the boot load with its key count, a failure with its cause, the recovery.
// Screens that find nothing new log nothing.
func TestSanctionsListLogsEachStateChangeOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sanctions.json")
	writeFile(t, path, listOf(keyG, key2G))
	logs := &logSink{}
	s := mustList(t, path, time.Now, logs)
	ctx := context.Background()
	for i := 0; i < 5; i++ {
		_, _ = s.IsSanctioned(ctx, keyG)
	}
	writeFile(t, path, "nope")
	for i := 0; i < 5; i++ {
		_, _ = s.IsSanctioned(ctx, keyG)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		_, _ = s.IsSanctioned(ctx, keyG)
	}
	writeFile(t, path, listOf(keyG))
	for i := 0; i < 5; i++ {
		_, _ = s.IsSanctioned(ctx, keyG)
	}
	got := logs.all()
	want := []string{"loaded 2 keys", "SANCTIONS_LIST_FILE must be a JSON array", "no such file", "loaded 1 keys"}
	if len(got) != len(want) {
		t.Fatalf("logged %d lines, want %d: %q", len(got), len(want), got)
	}
	for i, w := range want {
		if !strings.Contains(got[i], w) {
			t.Fatalf("line %d = %q, want it to contain %q", i, got[i], w)
		}
	}
}

// Readiness reads the file as it stands: ok while it loads, degraded (with an error class, no path) while it fails.
func TestSanctionsListReadiness(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sanctions.json")
	writeFile(t, path, listOf(keyG))
	s := mustList(t, path, time.Now, nil)
	if st, msg := s.Readiness(); st != "ok" || msg != "" {
		t.Fatalf("loaded: %q %q", st, msg)
	}
	writeFile(t, path, "nope")
	if st, msg := s.Readiness(); st != "degraded" || msg != "sanctions list malformed" {
		t.Fatalf("malformed: %q %q", st, msg)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if st, msg := s.Readiness(); st != "degraded" || msg != "sanctions list unreadable" {
		t.Fatalf("missing: %q %q", st, msg)
	}
}

// Build checks the file before it touches Mongo, so a bad list stops the boot with the variable's name.
func TestBuildRefusesABadSanctionsFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sanctions.json")
	writeFile(t, path, "nope")
	cfg := v3Config("sanctions_bad_file")
	cfg.MongoURL = "mongodb://127.0.0.1:1"
	cfg.SanctionsListFile = path
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := Build(ctx, cfg); err == nil || !strings.Contains(err.Error(), "SANCTIONS_LIST_FILE") {
		t.Fatalf("Build err = %v, want a SANCTIONS_LIST_FILE error", err)
	}
}

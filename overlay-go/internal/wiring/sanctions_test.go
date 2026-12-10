package wiring

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// writeSanctions writes body to path and moves its mtime forward by step, so a rewrite of equal size within the
// file system's timestamp resolution is still a change.
func writeSanctions(t *testing.T, path, body string, step int) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	mt := time.Unix(1_700_000_000+int64(step), 0)
	if err := os.Chtimes(path, mt, mt); err != nil {
		t.Fatal(err)
	}
}

func TestParseSanctionsList(t *testing.T) {
	notOnCurve := "02" + strings.Repeat("00", 32)
	cases := []struct {
		name string
		raw  string
		want []string
		err  string
	}{
		{"empty array lists nobody", "[]", nil, ""},
		{"valid", `["` + keyG + `","` + key2G + `"]`, []string{keyG, key2G}, ""},
		{"empty file", "", nil, "SANCTIONS_LIST_FILE must be a JSON array of compressed public keys"},
		{"not json", "nope", nil, "SANCTIONS_LIST_FILE must be a JSON array of compressed public keys"},
		{"json null", "null", nil, "SANCTIONS_LIST_FILE must be a JSON array of compressed public keys"},
		{"json object", `{"k":"` + keyG + `"}`, nil, "SANCTIONS_LIST_FILE must be a JSON array of compressed public keys"},
		{"number element", `[1]`, nil, "SANCTIONS_LIST_FILE[0] is not a compressed public key (02/03 + 64 hex)"},
		{"upper case", `["` + keyG + `","` + strings.ToUpper(key2G) + `"]`, nil, "SANCTIONS_LIST_FILE[1] must be lowercase hex"},
		{"not on the curve", `["` + notOnCurve + `"]`, nil, "SANCTIONS_LIST_FILE[0] is not a valid public key"},
		{"duplicate", `["` + keyG + `","` + keyG + `"]`, nil, "SANCTIONS_LIST_FILE[1] is a duplicate"},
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
	writeSanctions(t, bad, "nope", 0)
	if _, err := NewSanctionsList(bad); err == nil || !strings.Contains(err.Error(), "SANCTIONS_LIST_FILE must be a JSON array") {
		t.Fatalf("err = %v", err)
	}
}

func TestSanctionsListScreensCaseInsensitively(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sanctions.json")
	writeSanctions(t, path, `["`+keyG+`"]`, 0)
	s, err := NewSanctionsList(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for key, want := range map[string]bool{keyG: true, strings.ToUpper(keyG): true, key2G: false} {
		got, err := s.IsSanctioned(ctx, key)
		if err != nil || got != want {
			t.Fatalf("IsSanctioned(%s) = %v, %v; want %v", key, got, err, want)
		}
	}
}

// The file is the live list: an edit takes effect on the next screen, without a restart.
func TestSanctionsListPicksUpEdits(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sanctions.json")
	writeSanctions(t, path, `[]`, 0)
	s, err := NewSanctionsList(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if got, err := s.IsSanctioned(ctx, keyG); err != nil || got {
		t.Fatalf("before the edit: %v, %v", got, err)
	}
	writeSanctions(t, path, `["`+keyG+`"]`, 1)
	if got, err := s.IsSanctioned(ctx, keyG); err != nil || !got {
		t.Fatalf("after listing: %v, %v", got, err)
	}
	// same size, new content: keyG swapped for 2G
	writeSanctions(t, path, `["`+key2G+`"]`, 2)
	if got, err := s.IsSanctioned(ctx, keyG); err != nil || got {
		t.Fatalf("after the swap, G: %v, %v", got, err)
	}
	if got, err := s.IsSanctioned(ctx, key2G); err != nil || !got {
		t.Fatalf("after the swap, 2G: %v, %v", got, err)
	}
}

// Fail closed: a file that turns malformed or disappears answers an error, never "not sanctioned", and the last good
// list is not kept. Fixing the file recovers without a restart.
func TestSanctionsListFailsClosed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sanctions.json")
	writeSanctions(t, path, `["`+keyG+`"]`, 0)
	s, err := NewSanctionsList(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	writeSanctions(t, path, `["`+keyG+`",`, 1)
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

	writeSanctions(t, path, `["`+key2G+`"]`, 2)
	if got, err := s.IsSanctioned(ctx, key2G); err != nil || !got {
		t.Fatalf("after the fix: %v, %v", got, err)
	}
}

// Build checks the file before it touches Mongo, so a bad list stops the boot with the variable's name.
func TestBuildRefusesABadSanctionsFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sanctions.json")
	writeSanctions(t, path, "nope", 0)
	cfg := v3Config("sanctions_bad_file")
	cfg.MongoURL = "mongodb://127.0.0.1:1"
	cfg.SanctionsListFile = path
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := Build(ctx, cfg); err == nil || !strings.Contains(err.Error(), "SANCTIONS_LIST_FILE") {
		t.Fatalf("Build err = %v, want a SANCTIONS_LIST_FILE error", err)
	}
}

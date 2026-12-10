package wiring

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"strings"
	"sync"
	"time"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"

	"github.com/sirdeggen/mandala/overlay-go/internal/mandala"
)

const (
	// sanctionsRacyWindow: a stat taken less than this after the file's mtime is not trusted (git's racy-timestamp
	// rule). A rewrite in place within one mtime tick keeps inode, size and mtime, so only the content tells.
	sanctionsRacyWindow = 2 * time.Second
	// sanctionsRereadEvery bounds how long an unchanged stat is trusted at all: a backstop for file systems whose
	// timestamps say less than they should.
	sanctionsRereadEvery = 30 * time.Second
)

// ParseSanctionsList reads the SANCTIONS_LIST_FILE body: a JSON array of compressed identity keys (02/03 + 64 hex,
// on the curve). Keys are lowercased and repeats collapse, since the list is merged and edited live; anything that
// is not a valid compressed key fails the whole list. An empty array lists nobody.
func ParseSanctionsList(raw []byte) (map[string]bool, error) {
	var list []json.RawMessage
	if err := json.Unmarshal(raw, &list); err != nil || list == nil {
		return nil, errors.New("SANCTIONS_LIST_FILE must be a JSON array of compressed public keys")
	}
	set := make(map[string]bool, len(list))
	for i, elem := range list {
		var k string
		if err := json.Unmarshal(elem, &k); err != nil || !issuerKeyShape.MatchString(k) {
			return nil, fmt.Errorf("SANCTIONS_LIST_FILE[%d] is not a compressed public key (02/03 + 64 hex)", i)
		}
		k = strings.ToLower(k)
		if _, err := ec.PublicKeyFromString(k); err != nil {
			return nil, fmt.Errorf("SANCTIONS_LIST_FILE[%d] is not a valid public key", i)
		}
		set[k] = true
	}
	return set, nil
}

// SanctionsList is the file-backed screening provider. Each screen stats the file; it re-reads it when the stat
// changed (inode, size or mtime), when the cached stat is racy (taken within sanctionsRacyWindow of the mtime), or
// when the last read is sanctionsRereadEvery old, and re-parses only when the content hash moved. Replacing the file
// by atomic rename takes effect on the next submit without a restart. It fails closed: a file that is missing,
// unreadable or malformed answers an error (ERR_UNAVAILABLE at the screen), never "not sanctioned", and the last
// good list is not kept. A half-written file is malformed until it is whole.
type SanctionsList struct {
	path string
	now  func() time.Time
	logf func(format string, args ...any)

	mu      sync.Mutex
	info    os.FileInfo // the stat of the last read; nil forces a read
	readAt  time.Time
	parsed  bool // set/err hold the parse of the content hashed as sum
	sum     [sha256.Size]byte
	set     map[string]bool
	err     error
	errKind string // "unreadable" or "malformed" while err is set
	state   string // the last logged load state
}

var _ mandala.ScreeningProvider = (*SanctionsList)(nil)

// NewSanctionsList reads path once and refuses a list the screen would refuse, so a bad file stops the boot. The
// load (with its key count) is logged.
func NewSanctionsList(path string) (*SanctionsList, error) {
	return newSanctionsList(path, time.Now, log.Printf)
}

func newSanctionsList(path string, now func() time.Time, logf func(string, ...any)) (*SanctionsList, error) {
	s := &SanctionsList{path: path, now: now, logf: logf}
	if _, err := s.current(); err != nil {
		return nil, err
	}
	return s, nil
}

// IsSanctioned screens identityKey (compared in lowercase) against the file as it stands.
func (s *SanctionsList) IsSanctioned(_ context.Context, identityKey string) (bool, error) {
	set, err := s.current()
	if err != nil {
		return false, err
	}
	return set[strings.ToLower(identityKey)], nil
}

// Readiness is the mandala-sanctions-list check: "ok" while the file loads, "degraded" with the error class (no
// path, no key) while it fails. It reads the file as it stands, so a break shows without a submit.
func (s *SanctionsList) Readiness() (string, string) {
	if _, err := s.current(); err != nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		return "degraded", "sanctions list " + s.errKind
	}
	return "ok", ""
}

// current returns the list for the file as it stands (see SanctionsList for when it re-reads).
func (s *SanctionsList) current() (map[string]bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	fi, err := os.Stat(s.path)
	if err != nil {
		return s.unreadable(err)
	}
	if s.info != nil && os.SameFile(s.info, fi) && s.info.Size() == fi.Size() && s.info.ModTime().Equal(fi.ModTime()) &&
		s.readAt.Sub(fi.ModTime()) >= sanctionsRacyWindow && now.Sub(s.readAt) < sanctionsRereadEvery {
		return s.set, s.err
	}
	raw, err := os.ReadFile(s.path)
	if err != nil {
		return s.unreadable(err)
	}
	s.info, s.readAt = fi, now
	if sum := sha256.Sum256(raw); !s.parsed || sum != s.sum {
		s.parsed, s.sum = true, sum
		s.set, s.err = ParseSanctionsList(raw)
		s.errKind = ""
		if s.err != nil {
			s.set, s.errKind = nil, "malformed"
			s.report("failing: " + s.err.Error())
		} else {
			s.report(fmt.Sprintf("loaded %d keys (sha256 %x)", len(s.set), sum[:4]))
		}
	}
	return s.set, s.err
}

// unreadable records a stat or read failure; nothing is cached, so the next screen tries the file again.
func (s *SanctionsList) unreadable(err error) (map[string]bool, error) {
	s.info, s.parsed, s.set = nil, false, nil
	s.err, s.errKind = fmt.Errorf("SANCTIONS_LIST_FILE: %w", err), "unreadable"
	s.report("failing: " + s.err.Error())
	return nil, s.err
}

// report logs a load state once, when it differs from the last one logged.
func (s *SanctionsList) report(state string) {
	if state == s.state {
		return
	}
	s.state = state
	s.logf("wiring: sanctions list %s: %s", s.path, state)
}

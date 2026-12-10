package wiring

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"

	"github.com/sirdeggen/mandala/overlay-go/internal/mandala"
)

// ParseSanctionsList reads the SANCTIONS_LIST_FILE body: a JSON array of compressed identity keys in canonical
// lowercase hex, checked element by element like MANDALA_ISSUER_KEYS. An empty array lists nobody.
func ParseSanctionsList(raw []byte) (map[string]bool, error) {
	var list []json.RawMessage
	if err := json.Unmarshal(raw, &list); err != nil || list == nil {
		return nil, errors.New("SANCTIONS_LIST_FILE must be a JSON array of compressed public keys")
	}
	keys, err := parseKeyElems("SANCTIONS_LIST_FILE", list)
	if err != nil {
		return nil, err
	}
	set := make(map[string]bool, len(keys))
	for _, k := range keys {
		set[k] = true
	}
	return set, nil
}

// SanctionsList is the file-backed screening provider. Each screen stats the file and re-reads it only when it is a
// different file or its size or mtime moved, so an operator's edit takes effect on the next submit without a restart
// and a submit never reads the file per identity. It fails closed: a file that is missing, unreadable or malformed
// answers an error (the submit's ERR_UNAVAILABLE), never "not sanctioned", and the last good list is not kept. Write
// the file by atomic rename; a half-written file is malformed and stalls submits until it is whole.
type SanctionsList struct {
	path string

	mu   sync.Mutex
	info os.FileInfo // the stat the cached outcome was read under; nil forces a read
	set  map[string]bool
	err  error
}

var _ mandala.ScreeningProvider = (*SanctionsList)(nil)

// NewSanctionsList reads path once and refuses a list the screen would refuse, so a bad file stops the boot.
func NewSanctionsList(path string) (*SanctionsList, error) {
	s := &SanctionsList{path: path}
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

// current returns the list for the file as it stands, re-reading it when the stat changed. A parse failure is cached
// under its stat like a list, so a broken file is not re-read per identity; a stat or read failure clears the cache.
func (s *SanctionsList) current() (map[string]bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	fi, err := os.Stat(s.path)
	if err != nil {
		s.info = nil
		return nil, fmt.Errorf("SANCTIONS_LIST_FILE: %w", err)
	}
	if s.info == nil || !os.SameFile(s.info, fi) || s.info.Size() != fi.Size() || !s.info.ModTime().Equal(fi.ModTime()) {
		s.info = fi
		s.set, s.err = nil, nil
		raw, err := os.ReadFile(s.path)
		if err != nil {
			s.info = nil
			s.err = fmt.Errorf("SANCTIONS_LIST_FILE: %w", err)
		} else if s.set, err = ParseSanctionsList(raw); err != nil {
			s.err = err
		}
	}
	return s.set, s.err
}

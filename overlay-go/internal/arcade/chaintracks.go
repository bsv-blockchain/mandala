package arcade

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction/chaintracker"
)

// chaintracksHeader is the subset of go-chaintracks's header response this
// package reads (ChaintracksProvider.ts's ChaintracksHeader).
type chaintracksHeader struct {
	Height     uint32 `json:"height"`
	Hash       string `json:"hash"`
	MerkleRoot string `json:"merkleRoot"`
}

// DefaultChaintracksTimeout bounds one header or height request when NewChaintracks builds its own client. The engine
// passes the submit's context to IsValidRootForHeight, and this caps each call within it (S10).
const DefaultChaintracksTimeout = 10 * time.Second

// ErrSubmitBudget refuses a header lookup that would run into SubmitReserve. Verification fails before anything is
// written, so the submit answers a retryable fault instead of having its broadcast or commit cut.
var ErrSubmitBudget = errors.New("chaintracks: submit budget exhausted before verification finished")

// withinBudget cuts ctx SubmitReserve before its deadline, so header lookups (any number of them, one per proven
// ancestor) never use the time the broadcast and the commit need. A ctx without a deadline is left alone.
func withinBudget(ctx context.Context) (context.Context, context.CancelFunc, error) {
	deadline, ok := ctx.Deadline()
	if !ok {
		return ctx, func() {}, nil
	}
	left := time.Until(deadline) - SubmitReserve
	if left <= 0 {
		return nil, nil, ErrSubmitBudget
	}
	cut, cancel := context.WithTimeout(ctx, left)
	return cut, cancel, nil
}

// Chaintracks is a go-chaintracks-compatible HTTP client implementing
// go-sdk's chaintracker.ChainTracker — the Go mirror of
// ChaintracksProvider.ts's isValidRootForHeight/currentHeight pair.
type Chaintracks struct {
	baseURL string
	client  *http.Client
}

var _ chaintracker.ChainTracker = (*Chaintracks)(nil)

// NewChaintracks builds a Chaintracks client against {baseURL}{prefix}
// (e.g. baseURL "https://arcade.example/chaintracks", prefix "/v2"). A
// trailing slash on baseURL and a missing/trailing slash on prefix are
// normalized the same way ChaintracksProvider.ts's trimUrl/trimPrefix do;
// a nil client gets one with DefaultChaintracksTimeout.
func NewChaintracks(baseURL, prefix string, client *http.Client) *Chaintracks {
	if client == nil {
		client = &http.Client{Timeout: DefaultChaintracksTimeout}
	}
	return &Chaintracks{
		baseURL: trimTrailingSlash(baseURL) + normalizePrefix(prefix),
		client:  client,
	}
}

func trimTrailingSlash(s string) string {
	return strings.TrimRight(s, "/")
}

func normalizePrefix(prefix string) string {
	if prefix == "" {
		return ""
	}
	if !strings.HasPrefix(prefix, "/") {
		prefix = "/" + prefix
	}
	return strings.TrimRight(prefix, "/")
}

// IsValidRootForHeight fetches the header at height and reports whether its
// merkleRoot matches root. An unknown height (HTTP 404) is a non-error
// false, matching ChaintracksProvider.ts's isValidRootForHeight, which
// treats findHeaderForHeight()'s undefined the same way.
func (c *Chaintracks) IsValidRootForHeight(ctx context.Context, root *chainhash.Hash, height uint32) (bool, error) {
	header, err := c.headerForHeight(ctx, height)
	if err != nil {
		return false, err
	}
	if header == nil || root == nil {
		return false, nil
	}
	return header.MerkleRoot == root.String(), nil
}

// headerForHeight fetches {baseURL}/header/height/{height}; a 404 reports
// (nil, nil) — no error, just "no such header".
func (c *Chaintracks) headerForHeight(ctx context.Context, height uint32) (*chaintracksHeader, error) {
	ctx, cancel, err := withinBudget(ctx)
	if err != nil {
		return nil, err
	}
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s/header/height/%d", c.baseURL, height), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")

	resp, err := c.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusNotFound {
		return nil, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("chaintracks: header lookup for height %d failed: %s", height, resp.Status)
	}

	var header chaintracksHeader
	if err := json.NewDecoder(resp.Body).Decode(&header); err != nil {
		return nil, fmt.Errorf("chaintracks: decode header response for height %d: %w", height, err)
	}
	return &header, nil
}

// CurrentHeight fetches {baseURL}/height.
func (c *Chaintracks) CurrentHeight(ctx context.Context) (uint32, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/height", nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Accept", "application/json")

	resp, err := c.client.Do(req)
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return 0, fmt.Errorf("chaintracks: height lookup failed: %s", resp.Status)
	}

	var data struct {
		Height uint32 `json:"height"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		return 0, fmt.Errorf("chaintracks: decode height response: %w", err)
	}
	return data.Height, nil
}

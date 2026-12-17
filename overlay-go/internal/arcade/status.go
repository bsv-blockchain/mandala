package arcade

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// StatusQueryTimeout bounds one GET /tx/{txid} when NewStatusClient builds its own client. The eviction worker asks once
// per transaction it decides on; a slow Arcade fails fast and is retried on the worker's next pass.
const StatusQueryTimeout = 3 * time.Second

// ErrNotFound is Status's answer for a txid Arcade does not know (404).
var ErrNotFound = errors.New("arcade: transaction not known")

// maxStatusBody caps the GET /tx/{txid} body read; a status document is a few hundred bytes plus a merkle path.
const maxStatusBody = 1 << 20

// TxStatus is the subset of Arcade's GET /tx/{txid} answer (the same document its broadcast response and callbacks
// carry: txid, txStatus, extraInfo, and blockHash/blockHeight/merklePath once mined) that the eviction check reads.
type TxStatus struct {
	Txid       string `json:"txid"`
	TxStatus   string `json:"txStatus"`
	ExtraInfo  string `json:"extraInfo"`
	BlockHash  string `json:"blockHash"`
	MerklePath string `json:"merklePath"`
}

// Verdict is what one GET /tx/{txid} answer says about whether the transaction can still be mined.
type Verdict int

const (
	// Undecided: in flight, retrying, a double-spend attempt, an orphan or a stale-block answer; ask again later.
	Undecided Verdict = iota
	// Rejected: a final rejection (IsTerminalStatus) with no blockHash and no merklePath.
	Rejected
	// Seen: the network holds it (a SEEN_* status that is not an orphan, ACCEPTED_BY_NETWORK) but nothing puts it in a
	// block. It may still be mined or still be rejected, so the eviction worker keeps asking.
	Seen
	// Mined: block evidence. A block hash or merkle path (on any status but MINED_IN_STALE_BLOCK), or MINED,
	// IMMUTABLE, STUMP_PROCESSING.
	Mined
)

func (v Verdict) String() string {
	switch v {
	case Rejected:
		return "rejected"
	case Seen:
		return "seen"
	case Mined:
		return "mined"
	}
	return "undecided"
}

// Verdict classifies the answer, by status first: a stale-block answer is Undecided whatever block fields it carries
// (the block is not on the main chain), and a final-rejection status is Rejected whatever extraInfo says (unless block
// fields contradict it). One Rejected read is not proof the transaction can never be mined (peers disagree, and
// Arcade's record can move from REJECTED back to SEEN and MINED); the eviction worker requires Rejected on two reads a
// settle delay apart.
func (s TxStatus) Verdict() Verdict {
	upper := strings.ToUpper(s.TxStatus)
	switch {
	case upper == "MINED_IN_STALE_BLOCK":
		return Undecided
	case s.BlockHash != "" || s.MerklePath != "":
		return Mined
	case IsTerminalStatus(upper):
		return Rejected
	case upper == "MINED" || upper == "IMMUTABLE" || upper == "STUMP_PROCESSING":
		return Mined
	case IsDoubtfulStatus(s.TxStatus, s.ExtraInfo):
		return Undecided
	case upper == "ACCEPTED_BY_NETWORK" || strings.HasPrefix(upper, "SEEN_"):
		return Seen
	}
	return Undecided
}

// StatusClient reads a transaction's current status from Arcade (GET {baseURL}/tx/{txid}). It is separate from the
// Broadcaster so its client can carry its own timeout.
type StatusClient struct {
	baseURL string
	apiKey  string
	client  *http.Client
}

// NewStatusClient builds a StatusClient. apiKey is optional (sent as a Bearer token, as the Broadcaster does); a nil
// client gets one bounded by StatusQueryTimeout.
func NewStatusClient(baseURL, apiKey string, client *http.Client) *StatusClient {
	if client == nil {
		client = &http.Client{Timeout: StatusQueryTimeout}
	}
	return &StatusClient{baseURL: strings.TrimRight(baseURL, "/"), apiKey: apiKey, client: client}
}

// Status returns Arcade's current record of txid (64 lowercase hex). Only a 200 whose JSON names the same txid is an
// answer; a 404 is ErrNotFound; anything else is an error, so a caller deciding whether to evict fails closed.
func (c *StatusClient) Status(ctx context.Context, txid string) (TxStatus, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/tx/"+txid, nil)
	if err != nil {
		return TxStatus{}, err
	}
	req.Header.Set("Accept", "application/json")
	if c.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.apiKey)
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return TxStatus{}, fmt.Errorf("arcade: status of %s: %w", txid, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxStatusBody))
	if err != nil {
		return TxStatus{}, fmt.Errorf("arcade: status of %s: %w", txid, err)
	}
	if resp.StatusCode == http.StatusNotFound {
		return TxStatus{}, fmt.Errorf("%w: %s", ErrNotFound, txid)
	}
	if resp.StatusCode != http.StatusOK {
		return TxStatus{}, fmt.Errorf("arcade: status of %s: HTTP %d", txid, resp.StatusCode)
	}
	var s TxStatus
	if err := json.Unmarshal(body, &s); err != nil {
		return TxStatus{}, fmt.Errorf("arcade: status of %s: %w", txid, err)
	}
	s.Txid = strings.ToLower(s.Txid)
	if s.Txid != txid {
		return TxStatus{}, fmt.Errorf("arcade: status of %s answered for %q", txid, s.Txid)
	}
	return s, nil
}

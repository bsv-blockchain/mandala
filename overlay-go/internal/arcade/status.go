package arcade

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// StatusQueryTimeout bounds one GET /tx/{txid} when NewStatusClient builds its own client. The query runs inside an
// /arc-ingest callback, before eviction takes the maintenance gate, so a hung Arcade must not hold the callback open.
const StatusQueryTimeout = 10 * time.Second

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

// FinallyRejected reports whether Arcade's own record says the transaction can never be mined: a final-rejection
// status (IsTerminalStatus) and no sign of a block (no blockHash, no merklePath). It is what eviction requires before
// unwinding anything; every other answer keeps the transaction.
func (s TxStatus) FinallyRejected() bool {
	return IsTerminalStatus(s.TxStatus) && s.BlockHash == "" && s.MerklePath == ""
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
// answer; anything else (404 included: Arcade does not know the transaction it just called back about) is an error,
// so a caller deciding whether to evict fails closed.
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

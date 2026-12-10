package httpapi

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sirdeggen/mandala/overlay-go/internal/mandalatest"
	"github.com/sirdeggen/mandala/overlay-go/internal/testmongo"
)

// writeSanctionsFile writes body and moves the mtime to step, so successive writes always read as a change.
func writeSanctionsFile(t *testing.T, path, body string, step int) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	mt := time.Unix(1_700_000_000+int64(step), 0)
	if err := os.Chtimes(path, mt, mt); err != nil {
		t.Fatal(err)
	}
}

// SANCTIONS_LIST_FILE on the real stack: listing the receiver (after boot, no restart) refuses the transfer with
// 409 ERR_SANCTIONED; a malformed file answers 503 ERR_UNAVAILABLE (retryable), never an admission; fixing the file
// admits the same bytes.
func TestSubmitScreensAgainstTheSanctionsFile(t *testing.T) {
	const node = "mandala3_test_sanctions_flow"
	testmongo.DB(t, node+"_lookup_services")
	path := filepath.Join(t.TempDir(), "sanctions.json")
	writeSanctionsFile(t, path, `[]`, 0)
	cfg := flowConfig(node)
	cfg.SanctionsListFile = path
	f := openFlowApp(t, cfg)

	I, H, R := mandalatest.Issuer, mandalatest.Holder, mandalatest.Receiver
	dep, topic := f.deploy(t, "SNC")
	iss := mandalatest.Issue(t, dep, 0, I, H, 1000)
	f.mustPost(t, iss, topic)

	writeSanctionsFile(t, path, `["`+R.Identity+`"]`, 1)
	xfer := mandalatest.Transfer(t, iss, 1, R, 400)
	status, body := f.post(t, xfer, topic)
	if status != http.StatusConflict || body["code"] != CodeSanctioned || body["description"] != "identity "+R.Identity+" is sanctioned" {
		t.Fatalf("listed receiver: %d %v", status, body)
	}

	writeSanctionsFile(t, path, `["`+R.Identity+`",`, 2)
	status, body = f.post(t, xfer, topic)
	if status != http.StatusServiceUnavailable || body["code"] != CodeUnavailable || body["retryable"] != true {
		t.Fatalf("malformed list: %d %v", status, body)
	}

	writeSanctionsFile(t, path, `[]`, 3)
	f.mustPost(t, xfer, topic)
}

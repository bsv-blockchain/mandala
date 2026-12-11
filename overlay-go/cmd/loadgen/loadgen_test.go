package main

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/sirdeggen/mandala/overlay-go/internal/httpapi"
	"github.com/sirdeggen/mandala/overlay-go/internal/mandalatest"
	"github.com/sirdeggen/mandala/overlay-go/internal/testmongo"
	"github.com/sirdeggen/mandala/overlay-go/internal/wiring"
)

const testNode = testmongo.Prefix + "loadgen"

// bootOverlay serves the production stack (wiring.Build, App.Start, httpapi.New) on a loopback port, with Arcade
// pointed at arcadeURL when it is not empty, and returns the base URL.
func bootOverlay(t *testing.T, arcadeURL string) string {
	t.Helper()
	testmongo.DB(t, testNode+"_lookup_services")
	ctx := context.Background()
	app, err := wiring.Build(ctx, wiring.Config{
		NodeName:         testNode,
		ServerPrivKeyHex: mandalatest.Overlay.PrivHex(),
		HostingURL:       "http://localhost:8081",
		MongoURL:         testmongo.URI,
		Network:          "test",
		IssuerKeys:       []string{mandalatest.Issuer.Identity},
		ArcadeURL:        arcadeURL,
		// the token the overlay's broadcaster forwards as X-CallbackToken; the mock miner echoes it on /arc-ingest
		ArcadeCallbackToken: "perf-callback-token",
	})
	if err != nil {
		t.Fatalf("wiring.Build: %v", err)
	}
	if err := app.Start(ctx); err != nil {
		t.Fatalf("App.Start: %v", err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f := httpapi.New(app)
	go func() { _ = f.Listener(ln) }()
	t.Cleanup(func() {
		_ = f.Shutdown()
		app.Close()
		_ = app.Mongo.Client().Disconnect(context.Background())
	})
	return "http://" + ln.Addr().String()
}

func TestRunAdmitsEveryTransfer(t *testing.T) {
	for _, tc := range []struct {
		mode   string
		blocks time.Duration
		shape  string
	}{{chainMined, 0, shapeChain}, {chainUnmined, 0, shapeChain}, {chainMined, 20 * time.Millisecond, shapeChain}, {chainMined, 0, shapeFanout}} {
		mode := tc.mode
		t.Run(mode+"/blocks="+tc.blocks.String()+"/"+tc.shape, func(t *testing.T) {
			mock, err := startMockArcade("127.0.0.1:0", time.Millisecond)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = mock.Close() })
			url := bootOverlay(t, mock.URL())

			rep, err := run(context.Background(), config{
				URL:           url,
				Workers:       3,
				TxsPerWorker:  4,
				Tokens:        2,
				Chain:         mode,
				PostIssues:    2,
				Mock:          mock,
				BlockInterval: tc.blocks,
				Shape:         tc.shape,
				FanoutMax:     3, // 4 coins per worker: two fan-outs each
				CallbackToken: "perf-callback-token",
			})
			if err != nil {
				t.Fatalf("run: %v", err)
			}
			tr := rep.Phases["transfer"]
			if tr.OK != 12 || tr.Failed != 0 {
				t.Fatalf("transfer phase ok=%d failed=%d errors=%v, want 12 ok", tr.OK, tr.Failed, tr.Errors)
			}
			if is := rep.Phases["issue"]; is.OK != 3 || is.Failed != 0 {
				t.Fatalf("issue phase ok=%d failed=%d errors=%v, want 3 ok", is.OK, is.Failed, is.Errors)
			}
			if pi := rep.Phases["post-issue"]; pi.OK != 2 || pi.Failed != 0 {
				t.Fatalf("post-issue phase ok=%d failed=%d errors=%v, want 2 ok", pi.OK, pi.Failed, pi.Errors)
			}
			if fo := rep.Phases["fanout"]; tc.shape == shapeFanout && (fo.OK != 6 || fo.Failed != 0) {
				t.Fatalf("fanout phase ok=%d failed=%d errors=%v, want 6 ok", fo.OK, fo.Failed, fo.Errors)
			}
			if mock.Broadcasts() < 12+3+2+2 {
				t.Fatalf("mock Arcade saw %d broadcasts, want every admitted tx", mock.Broadcasts())
			}
			if mock.HeaderLookups() == 0 {
				t.Fatal("mock Chaintracks saw no header lookups: SPV did not consult it")
			}
			// Setup txs (2 deploys, 3 issues, the fan-outs, 2 post-issues) are settled at once: each one's MINED
			// callback goes out right after it is admitted, before anything spends it.
			settled := 2 + 3 + 2
			if tc.shape == shapeFanout {
				settled += 6
			}
			want := settled
			if tc.blocks > 0 {
				want += 12 // the miner delivers every transfer's proof too
			}
			cb := rep.Phases["arc-ingest"]
			if cb.OK != want || cb.Failed != 0 {
				t.Fatalf("arc-ingest ok=%d failed=%d errors=%v, want %d ok", cb.OK, cb.Failed, cb.Errors, want)
			}
		})
	}
}

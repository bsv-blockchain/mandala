package main

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestStartPprofOffWhenAddrEmpty(t *testing.T) {
	srv, err := startPprof("")
	if err != nil || srv != nil {
		t.Fatalf("startPprof(\"\") = %v, %v; want nil, nil", srv, err)
	}
}

func TestStartPprofServesProfilesOnItsOwnListener(t *testing.T) {
	srv, err := startPprof("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Close() })

	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Get("http://" + srv.Addr + "/debug/pprof/cmdline")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || len(body) == 0 {
		t.Fatalf("GET /debug/pprof/cmdline = %d %q", resp.StatusCode, body)
	}
}

func TestStartPprofRefusesABadAddr(t *testing.T) {
	if _, err := startPprof("not-an-addr"); err == nil || !strings.Contains(err.Error(), "PPROF_ADDR") {
		t.Fatalf("startPprof(bad) err = %v, want a PPROF_ADDR error", err)
	}
}

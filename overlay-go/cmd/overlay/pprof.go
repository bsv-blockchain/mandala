package main

import (
	"fmt"
	"log"
	"net"
	"net/http"
	"net/http/pprof"
	"runtime"
	"time"
)

// startPprof serves net/http/pprof on its own listener at addr (PPROF_ADDR) and turns on the mutex and block
// profiles. An empty addr is off and returns nil. It is a profiling aid for load tests: never expose the address
// publicly, since the profiles leak memory contents and the endpoints cost CPU.
func startPprof(addr string) (*http.Server, error) {
	if addr == "" {
		return nil, nil
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("PPROF_ADDR %q: %w", addr, err)
	}
	runtime.SetMutexProfileFraction(5)
	runtime.SetBlockProfileRate(int(10 * time.Microsecond)) // sample blocking events of about 10µs and up

	mux := http.NewServeMux()
	mux.HandleFunc("/debug/pprof/", pprof.Index)
	mux.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
	mux.HandleFunc("/debug/pprof/profile", pprof.Profile)
	mux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
	mux.HandleFunc("/debug/pprof/trace", pprof.Trace)
	srv := &http.Server{Addr: ln.Addr().String(), Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() {
		if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
			log.Printf("mandala overlay-go: pprof listener: %v", err)
		}
	}()
	log.Printf("mandala overlay-go: pprof on http://%s/debug/pprof/ (PPROF_ADDR)", srv.Addr)
	return srv, nil
}

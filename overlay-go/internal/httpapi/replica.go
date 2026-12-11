package httpapi

import (
	"context"

	"github.com/gofiber/fiber/v2"

	"github.com/sirdeggen/mandala/overlay-go/internal/wiring"
)

// notWriterDescription is a reader's answer to a write: retryable, so Arcade re-delivers and clients retry.
const notWriterDescription = "not the writer; retry"

// WriterTenure is one stretch of the replica being the writer (wiring.Tenure).
type WriterTenure interface {
	Done() <-chan struct{}
	Valid() bool
}

// WriterLease is the replica's writer lease. Admit returns the current tenure and true on the writer, nil and false
// on a reader, and nil and true on a replica that was never started (no lease, nothing gated). Role is
// wiring.RoleWriter, wiring.RoleReader, or "" before Start.
type WriterLease interface {
	Admit() (WriterTenure, bool)
	Role() string
}

// WithWriterLease gates the writes on the lease: on a reader /submit, /arc-ingest and every mutating /admin route
// answer a retryable 503 before anything else runs; on the writer each admitted write's ctx is cancelled when the
// tenure ends, and /submit re-checks the tenure before its engine call. /health/ready reports the role, and
// /health/writer answers 200 only on the writer.
func WithWriterLease(l WriterLease) ServerOption {
	return func(o *serverOptions) { o.writerLease = l }
}

// replicaLease adapts *wiring.Replica to WriterLease.
type replicaLease struct{ r *wiring.Replica }

func (l replicaLease) Admit() (WriterTenure, bool) {
	if !l.r.Started() {
		return nil, true
	}
	if t := l.r.Tenure(); t != nil {
		return t, true
	}
	return nil, false
}

func (l replicaLease) Role() string { return l.r.Role() }

// mountWriterGate puts the gate on the write routes themselves (f.Use with their prefix matches every spelling Fiber
// routes to them: any case, with or without a trailing slash): /submit, /arc-ingest (when mounted) and /admin.
func mountWriterGate(f *fiber.App, l WriterLease, arcIngest bool) {
	gate := writerGateMiddleware(l)
	f.Use("/submit", gate)
	f.Use("/admin", gate)
	if arcIngest {
		f.Use("/arc-ingest", gate)
	}
}

type tenureKey struct{}

// writerGateMiddleware refuses a write (any method but GET, HEAD and OPTIONS) on a reader, and on the writer ties the
// request's ctx to the tenure.
func writerGateMiddleware(l WriterLease) fiber.Handler {
	return func(c *fiber.Ctx) error {
		switch c.Method() {
		case fiber.MethodGet, fiber.MethodHead, fiber.MethodOptions:
			return c.Next()
		}
		t, ok := l.Admit()
		if !ok || (t != nil && !t.Valid()) {
			return notWriter(c)
		}
		if t == nil {
			return c.Next()
		}
		ctx, cancel := context.WithCancel(c.UserContext())
		defer cancel()
		go func() {
			select {
			case <-t.Done():
				cancel()
			case <-ctx.Done():
			}
		}()
		c.SetUserContext(context.WithValue(ctx, tenureKey{}, t))
		return c.Next()
	}
}

// writerFenceHolds is the re-check a write makes before its commit: true unless the request was admitted under a
// tenure that is no longer valid. Only a request through the gate carries a tenure; the gate sits on every write
// route.
func writerFenceHolds(ctx context.Context) bool {
	t, ok := ctx.Value(tenureKey{}).(WriterTenure)
	return !ok || t.Valid()
}

func notWriter(c *fiber.Ctx) error {
	c.Set(fiber.HeaderRetryAfter, "1")
	return verdictResponse(c, verdictUnavailable, notWriterDescription, "")
}

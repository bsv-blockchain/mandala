package httpapi

import (
	"context"
	"time"

	"github.com/gofiber/fiber/v2"

	"github.com/sirdeggen/mandala/overlay-go/internal/wiring"
)

// Pinger proves Mongo connectivity for /health/ready.
type Pinger func(ctx context.Context) error

// Readiness reports the owner-index check: "ok", or "degraded" with a public message (counts and error classes only).
type Readiness func() (status, message string)

// ownerIndexCheckName keeps the TS overlay-express check name.
const ownerIndexCheckName = "mandala-owner-index"

type readyCheck struct {
	Name    string `json:"name"`
	Status  string `json:"status"`
	Message string `json:"message"`
}

type readyBody struct {
	Status string       `json:"status"`
	Role   string       `json:"role,omitempty"`
	Checks []readyCheck `json:"checks,omitempty"`
}

// WithReadiness adds the mandala-owner-index check to /health/ready (V-9).
func WithReadiness(r Readiness) ServerOption {
	return func(o *serverOptions) { o.readiness = r }
}

// registerHealthRoutes wires /health, /health/live (the process is up), /health/ready (Mongo ping, then the
// owner-index check, which degrades but never fails readiness; with a lease it reports the replica's role, and a reader,
// which runs no owner-index maintenance, skips that check and stays ready) and /health/writer (200 on the writer, or
// without a lease; 503 on a reader), the probe an ingress can use to route writes to the writer.
func registerHealthRoutes(f *fiber.App, ping Pinger, readiness Readiness, lease WriterLease) {
	f.Get("/health", healthOKHandler)
	f.Get("/health/live", healthOKHandler)
	f.Get("/health/ready", healthReadyHandler(ping, readiness, lease))
	f.Get("/health/writer", healthWriterHandler(lease))
}

func leaseRole(lease WriterLease) string {
	if lease == nil {
		return ""
	}
	return lease.Role()
}

func healthWriterHandler(lease WriterLease) fiber.Handler {
	return func(c *fiber.Ctx) error {
		role := leaseRole(lease)
		if role == wiring.RoleReader {
			return c.Status(fiber.StatusServiceUnavailable).JSON(readyBody{Status: "error", Role: role})
		}
		return c.Status(fiber.StatusOK).JSON(readyBody{Status: "ok", Role: role})
	}
}

func healthOKHandler(c *fiber.Ctx) error {
	return c.Status(fiber.StatusOK).JSON(fiber.Map{"status": "ok"})
}

func healthReadyHandler(ping Pinger, readiness Readiness, lease WriterLease) fiber.Handler {
	return func(c *fiber.Ctx) error {
		if ping != nil {
			ctx, cancel := context.WithTimeout(c.UserContext(), 2*time.Second)
			defer cancel()
			if err := ping(ctx); err != nil {
				return c.Status(fiber.StatusServiceUnavailable).JSON(fiber.Map{"status": "error"})
			}
		}
		role := leaseRole(lease)
		if readiness != nil && role != wiring.RoleReader {
			if status, message := readiness(); status == "degraded" {
				return c.Status(fiber.StatusOK).JSON(readyBody{
					Status: "degraded",
					Role:   role,
					Checks: []readyCheck{{Name: ownerIndexCheckName, Status: "degraded", Message: message}},
				})
			}
		}
		return c.Status(fiber.StatusOK).JSON(readyBody{Status: "ok", Role: role})
	}
}

package httpapi

import (
	"context"
	"time"

	"github.com/gofiber/fiber/v2"
)

// Pinger proves Mongo connectivity for /health/ready.
type Pinger func(ctx context.Context) error

// Readiness reports the owner-index check: "ok", or "degraded" with a public message (counts and error classes only).
type Readiness func() (status, message string)

// ownerIndexCheckName keeps the TS overlay-express check name.
const ownerIndexCheckName = "mandala-owner-index"

// sanctionsListCheckName names the SANCTIONS_LIST_FILE load-state check.
const sanctionsListCheckName = "mandala-sanctions-list"

// namedReadiness is one /health/ready check; a nil Readiness is skipped.
type namedReadiness struct {
	name  string
	check Readiness
}

type readyCheck struct {
	Name    string `json:"name"`
	Status  string `json:"status"`
	Message string `json:"message"`
}

type readyBody struct {
	Status string       `json:"status"`
	Checks []readyCheck `json:"checks,omitempty"`
}

// WithReadiness adds the mandala-owner-index check to /health/ready (V-9).
func WithReadiness(r Readiness) ServerOption {
	return func(o *serverOptions) { o.readiness = r }
}

// WithSanctionsReadiness adds the mandala-sanctions-list check to /health/ready. Like the owner index it degrades
// readiness but never fails it: a broken list refuses only token submits (reads, lookups and KYC submits still work),
// and every replica reads the same file, so failing readiness would take the whole overlay out of rotation.
func WithSanctionsReadiness(r Readiness) ServerOption {
	return func(o *serverOptions) { o.sanctionsReadiness = r }
}

// registerHealthRoutes wires /health, /health/live (the process is up) and /health/ready (Mongo ping, then the
// owner-index and sanctions-list checks, which degrade but never fail readiness).
func registerHealthRoutes(f *fiber.App, ping Pinger, readiness []namedReadiness) {
	f.Get("/health", healthOKHandler)
	f.Get("/health/live", healthOKHandler)
	f.Get("/health/ready", healthReadyHandler(ping, readiness))
}

func healthOKHandler(c *fiber.Ctx) error {
	return c.Status(fiber.StatusOK).JSON(fiber.Map{"status": "ok"})
}

func healthReadyHandler(ping Pinger, readiness []namedReadiness) fiber.Handler {
	return func(c *fiber.Ctx) error {
		if ping != nil {
			ctx, cancel := context.WithTimeout(c.UserContext(), 2*time.Second)
			defer cancel()
			if err := ping(ctx); err != nil {
				return c.Status(fiber.StatusServiceUnavailable).JSON(fiber.Map{"status": "error"})
			}
		}
		var degraded []readyCheck
		for _, r := range readiness {
			if r.check == nil {
				continue
			}
			if status, message := r.check(); status == "degraded" {
				degraded = append(degraded, readyCheck{Name: r.name, Status: "degraded", Message: message})
			}
		}
		if len(degraded) > 0 {
			return c.Status(fiber.StatusOK).JSON(readyBody{Status: "degraded", Checks: degraded})
		}
		return c.Status(fiber.StatusOK).JSON(readyBody{Status: "ok"})
	}
}

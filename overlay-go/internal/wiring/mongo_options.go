package wiring

import (
	"time"

	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// The Mongo client's bounds (P6). Connect and server selection are bounded so an unreachable primary fails the
// request instead of hanging it; the pool size is explicit. There is deliberately no client-wide operation timeout:
// it would also cut the boot and interval scans, which run over every output. Request-path operations are bounded by
// httpapi's deadlines: the request deadline on /lookup and /admin/*, the phase budgets on /submit. /arc-ingest and
// /health carry none of their own. Options in MONGO_URL override these.
const (
	mongoConnectTimeout         = 10 * time.Second
	mongoServerSelectionTimeout = 10 * time.Second
	mongoMaxPoolSize            = 100
)

// mongoClientOptions applies the bounds above, then the URI (whose options win).
func mongoClientOptions(uri string) *options.ClientOptions {
	return options.Client().
		SetConnectTimeout(mongoConnectTimeout).
		SetServerSelectionTimeout(mongoServerSelectionTimeout).
		SetMaxPoolSize(mongoMaxPoolSize).
		ApplyURI(uri)
}

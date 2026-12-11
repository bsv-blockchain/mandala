package wiring

import "testing"

// P6: the Mongo client has explicit connect and server-selection timeouts and an explicit pool size, so an unreachable
// primary fails a request instead of hanging it; the URI's own options still win.
func TestMongoClientOptionsBoundConnectAndSelection(t *testing.T) {
	o := mongoClientOptions("mongodb://localhost:27017")
	if o.ConnectTimeout == nil || *o.ConnectTimeout != mongoConnectTimeout || mongoConnectTimeout <= 0 {
		t.Fatalf("ConnectTimeout = %v, want %v", o.ConnectTimeout, mongoConnectTimeout)
	}
	if o.ServerSelectionTimeout == nil || *o.ServerSelectionTimeout != mongoServerSelectionTimeout || mongoServerSelectionTimeout <= 0 {
		t.Fatalf("ServerSelectionTimeout = %v, want %v", o.ServerSelectionTimeout, mongoServerSelectionTimeout)
	}
	if o.MaxPoolSize == nil || *o.MaxPoolSize != mongoMaxPoolSize {
		t.Fatalf("MaxPoolSize = %v, want %d", o.MaxPoolSize, mongoMaxPoolSize)
	}
	if o.Timeout != nil {
		t.Fatalf("Timeout = %v, want unset (a client-wide operation timeout would also cut the boot and interval scans)", *o.Timeout)
	}

	o = mongoClientOptions("mongodb://localhost:27017/?maxPoolSize=7&serverSelectionTimeoutMS=1500")
	if *o.MaxPoolSize != 7 || o.ServerSelectionTimeout.Milliseconds() != 1500 {
		t.Fatalf("URI options must override the defaults: pool %d, selection %v", *o.MaxPoolSize, *o.ServerSelectionTimeout)
	}
}

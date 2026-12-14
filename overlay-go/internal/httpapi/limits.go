package httpapi

import (
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"
)

// The connection timeouts (S3). fasthttp's read timeout covers reading one whole request, body included, so a
// slowloris client is cut after readTimeout; the write timeout covers writing the response; an idle keep-alive
// connection is closed after idleTimeout.
const (
	readTimeout  = 30 * time.Second
	writeTimeout = 30 * time.Second
	idleTimeout  = 60 * time.Second
)

// Limits are the HTTP server's resource bounds (S3, P6). LimitsFromEnv reads them; DefaultLimits are the values of
// unset variables.
//
// BodyLimit: fasthttp buffers every request body before routing, so this caps memory per request on every route.
// The worst case is MaxConnections × BodyLimit of buffered bodies (2 GiB at the defaults); MaxConnsPerIP caps one
// peer's share (256 MiB). A Mandala submit's BEEF is about 1.3–1.5 KB per transaction (the testdata vectors), so
// 4 MiB still carries well over two thousand unconfirmed ancestors; the TS overlay's 1 GiB was a memory-exhaustion
// primitive, not a real need.
//
// MaxConnsPerIP: concurrent connections per TCP peer, 0 disables. fasthttp counts it per connection, before any
// header is read, so behind a proxy it caps the proxy's own connections (TRUSTED_PROXY_HEADER does not apply).
//
// RequestTimeout: the deadline of the read routes (/lookup, /admin/*) and, on /submit, of the wait for the
// maintenance gate. Once a submit holds its gate slot its phases run on fixed budgets of their own, detached from the
// request (preEngineBudget, arcade.EngineBudget, postEngineBudget in submit.go), so no request deadline can cut the
// engine's mark-spent, broadcast and commit in the middle.
//
// SubmitPerMinute, LookupPerMinute, AdminPerMinute: per-client sliding-window limits, 0 disables. The client is the
// TCP peer unless ProxyHeader is set, in which case it is that header's first valid IP, read only from a peer in
// TrustedProxies; an IPv6 client is keyed by its /64. Behind a proxy without that config every client shares the
// proxy's budget (ProxyWarning, and a first-request warning from a private peer).
type Limits struct {
	BodyLimit       int
	MaxConnections  int
	MaxConnsPerIP   int
	RequestTimeout  time.Duration
	SubmitPerMinute int
	LookupPerMinute int
	AdminPerMinute  int
	ProxyHeader     string
	TrustedProxies  []string
}

// DefaultLimits are the bounds applied when nothing is configured.
func DefaultLimits() Limits {
	return Limits{
		BodyLimit:       4 << 20,
		MaxConnections:  512,
		MaxConnsPerIP:   64,
		RequestTimeout:  30 * time.Second,
		SubmitPerMinute: 120,
		LookupPerMinute: 1200,
		AdminPerMinute:  600,
	}
}

// LimitsFromEnv reads HTTP_BODY_LIMIT_BYTES, HTTP_MAX_CONNECTIONS, HTTP_MAX_CONNS_PER_IP, HTTP_REQUEST_TIMEOUT,
// RATE_LIMIT_SUBMIT_PER_MINUTE, RATE_LIMIT_LOOKUP_PER_MINUTE, RATE_LIMIT_ADMIN_PER_MINUTE, TRUSTED_PROXY_HEADER and
// TRUSTED_PROXIES; unset means the default, anything malformed is a boot error. The proxy pair is all or nothing: a
// header trusted from any peer would let every client choose its own rate-limit key. Proxy entries are stored
// canonical, the form Fiber matches single addresses by.
func LimitsFromEnv(getenv func(string) string) (Limits, error) {
	l := DefaultLimits()
	var err error
	if l.BodyLimit, err = positiveInt(getenv, "HTTP_BODY_LIMIT_BYTES", l.BodyLimit); err != nil {
		return Limits{}, err
	}
	if l.MaxConnections, err = positiveInt(getenv, "HTTP_MAX_CONNECTIONS", l.MaxConnections); err != nil {
		return Limits{}, err
	}
	if l.MaxConnsPerIP, err = rate(getenv, "HTTP_MAX_CONNS_PER_IP", l.MaxConnsPerIP); err != nil {
		return Limits{}, err
	}
	if raw := getenv("HTTP_REQUEST_TIMEOUT"); raw != "" {
		d, perr := time.ParseDuration(raw)
		if perr != nil || d <= 0 {
			return Limits{}, fmt.Errorf("HTTP_REQUEST_TIMEOUT must be a positive Go duration (e.g. 30s), got %q", raw)
		}
		l.RequestTimeout = d
	}
	if l.SubmitPerMinute, err = rate(getenv, "RATE_LIMIT_SUBMIT_PER_MINUTE", l.SubmitPerMinute); err != nil {
		return Limits{}, err
	}
	if l.LookupPerMinute, err = rate(getenv, "RATE_LIMIT_LOOKUP_PER_MINUTE", l.LookupPerMinute); err != nil {
		return Limits{}, err
	}
	if l.AdminPerMinute, err = rate(getenv, "RATE_LIMIT_ADMIN_PER_MINUTE", l.AdminPerMinute); err != nil {
		return Limits{}, err
	}
	header, proxies := strings.TrimSpace(getenv("TRUSTED_PROXY_HEADER")), strings.TrimSpace(getenv("TRUSTED_PROXIES"))
	if (header == "") != (proxies == "") {
		return Limits{}, fmt.Errorf("TRUSTED_PROXY_HEADER and TRUSTED_PROXIES must be set together")
	}
	if header != "" {
		l.ProxyHeader = header
		for i, p := range strings.Split(proxies, ",") {
			p = strings.TrimSpace(p)
			if ip := net.ParseIP(p); ip != nil {
				p = ip.String()
			} else if _, ipnet, cerr := net.ParseCIDR(p); cerr == nil {
				p = ipnet.String()
			} else {
				return Limits{}, fmt.Errorf("TRUSTED_PROXIES[%d] must be an IP address or CIDR, got %q", i, p)
			}
			l.TrustedProxies = append(l.TrustedProxies, p)
		}
	}
	return l, nil
}

func positiveInt(getenv func(string) string, name string, def int) (int, error) {
	raw := getenv(name)
	if raw == "" {
		return def, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("%s must be a positive integer, got %q", name, raw)
	}
	return n, nil
}

func rate(getenv func(string) string, name string, def int) (int, error) {
	raw := getenv(name)
	if raw == "" {
		return def, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("%s must be a non-negative integer (0 disables it), got %q", name, raw)
	}
	return n, nil
}

// WithLimits sets the server's resource bounds; without it newServer applies DefaultLimits.
func WithLimits(l Limits) ServerOption {
	return func(o *serverOptions) { o.limits = &l }
}

// ProxyWarning is the boot warning when rate limits are on and no proxy header is configured: behind an ingress or a
// load balancer every client then shares one budget. Empty when it does not apply.
func (l Limits) ProxyWarning() string {
	if l.ProxyHeader != "" || (l.SubmitPerMinute == 0 && l.LookupPerMinute == 0 && l.AdminPerMinute == 0) {
		return ""
	}
	return "WARNING: rate limits key on the TCP peer address because TRUSTED_PROXY_HEADER is not set. Behind an ingress " +
		"or load balancer every client shares the proxy's budget, so one client can exhaust it for all. Set " +
		"TRUSTED_PROXY_HEADER and TRUSTED_PROXIES (see overlay-go/.env.example)."
}

// privatePeer reports a loopback, private or link-local address: most likely a proxy, not a client.
func privatePeer(ip net.IP) bool {
	return ip != nil && (ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast())
}

// rateKey is the rate-limit key of a client address: an IPv6 address is masked to its /64 (one subscriber's usual
// allocation, so rotating addresses inside it buys no fresh budget); IPv4 and anything unparseable are used as is.
func rateKey(addr string) string {
	ip := net.ParseIP(addr)
	if ip == nil {
		return addr
	}
	if v4 := ip.To4(); v4 != nil {
		return v4.String()
	}
	return (&net.IPNet{IP: ip.Mask(net.CIDRMask(64, 128)), Mask: net.CIDRMask(64, 128)}).String()
}

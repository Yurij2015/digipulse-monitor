package worker

import (
	"context"
	"net"
	"sync"
	"time"
)

const (
	dnsCacheTTL     = 3 * time.Minute
	dnsCacheMaxSize = 50000
	dnsQueryTimeout = 3 * time.Second
)

type dnsCacheEntry struct {
	ips       []net.IP
	expiresAt time.Time
}

// directDNSResolver queries public DNS servers (1.1.1.1 with 8.8.8.8 fallback)
// directly over UDP, bypassing Docker's embedded 127.0.0.11 resolver inside
// dockerd. It also caches IPv4 lookups briefly for HTTP/SSL/Port checks so
// multi-check sites resolve once instead of hammering DNS on every probe.
type directDNSResolver struct {
	primary  *net.Resolver
	fallback *net.Resolver
	dialer   *net.Dialer

	mu    sync.RWMutex
	cache map[string]dnsCacheEntry
}

func newDirectDNSResolver() *directDNSResolver {
	return &directDNSResolver{
		primary:  makeUDPResolver("1.1.1.1:53"),
		fallback: makeUDPResolver("8.8.8.8:53"),
		dialer: &net.Dialer{
			Timeout:   5 * time.Second,
			KeepAlive: 30 * time.Second,
		},
		cache: make(map[string]dnsCacheEntry),
	}
}

func makeUDPResolver(server string) *net.Resolver {
	d := &net.Dialer{Timeout: dnsQueryTimeout}
	return &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
			return d.DialContext(ctx, "udp4", server)
		},
	}
}

// lookupIPv4 resolves IPv4 addresses directly against public DNS (no cache).
// Used by the explicit "dns" check type so live DNS outages are always caught.
func (r *directDNSResolver) lookupIPv4(ctx context.Context, host string) ([]net.IP, error) {
	if ip := net.ParseIP(host); ip != nil {
		return []net.IP{ip}, nil
	}
	if host == "localhost" {
		return []net.IP{net.IPv4(127, 0, 0, 1)}, nil
	}

	qCtx, cancel := context.WithTimeout(ctx, dnsQueryTimeout)
	defer cancel()

	ips, err := r.primary.LookupIP(qCtx, "ip4", host)
	if err == nil && len(ips) > 0 {
		return ips, nil
	}

	fbCtx, fbCancel := context.WithTimeout(ctx, dnsQueryTimeout)
	defer fbCancel()

	return r.fallback.LookupIP(fbCtx, "ip4", host)
}

// lookupIPv4Cached resolves IPv4 addresses with a short in-memory TTL cache.
func (r *directDNSResolver) lookupIPv4Cached(ctx context.Context, host string) ([]net.IP, error) {
	if ip := net.ParseIP(host); ip != nil {
		return []net.IP{ip}, nil
	}
	if host == "localhost" {
		return []net.IP{net.IPv4(127, 0, 0, 1)}, nil
	}

	now := time.Now()
	r.mu.RLock()
	entry, ok := r.cache[host]
	r.mu.RUnlock()
	if ok && now.Before(entry.expiresAt) {
		return entry.ips, nil
	}

	ips, err := r.lookupIPv4(ctx, host)
	if err != nil || len(ips) == 0 {
		return ips, err
	}

	r.mu.Lock()
	if len(r.cache) >= dnsCacheMaxSize {
		r.cache = make(map[string]dnsCacheEntry)
	}
	r.cache[host] = dnsCacheEntry{
		ips:       ips,
		expiresAt: now.Add(dnsCacheTTL),
	}
	r.mu.Unlock()

	return ips, nil
}

// dialContext resolves the host to IPv4 via the cached direct resolver and
// dials tcp4 directly, avoiding Docker's 127.0.0.11 DNS proxy and AAAA timeouts.
func (r *directDNSResolver) dialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return r.dialer.DialContext(ctx, network, addr)
	}

	ips, err := r.lookupIPv4Cached(ctx, host)
	if err != nil || len(ips) == 0 {
		return nil, err
	}

	return r.dialer.DialContext(ctx, "tcp4", net.JoinHostPort(ips[0].String(), port))
}

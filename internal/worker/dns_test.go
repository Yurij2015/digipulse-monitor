package worker

import (
	"context"
	"net"
	"testing"
	"time"
)

func TestDirectDNSResolverLiterals(t *testing.T) {
	r := newDirectDNSResolver()

	ips, err := r.lookupIPv4Cached(context.Background(), "127.0.0.1")
	if err != nil || len(ips) != 1 || ips[0].String() != "127.0.0.1" {
		t.Fatalf("expected 127.0.0.1 passthrough, got ips=%v err=%v", ips, err)
	}

	ips, err = r.lookupIPv4Cached(context.Background(), "localhost")
	if err != nil || len(ips) != 1 || ips[0].String() != "127.0.0.1" {
		t.Fatalf("expected localhost -> 127.0.0.1, got ips=%v err=%v", ips, err)
	}
}

func TestDirectDNSResolverCacheHit(t *testing.T) {
	r := newDirectDNSResolver()
	cachedIP := net.IPv4(93, 184, 216, 34)

	r.mu.Lock()
	r.cache["cached.example.invalid"] = dnsCacheEntry{
		ips:       []net.IP{cachedIP},
		expiresAt: time.Now().Add(time.Minute),
	}
	r.mu.Unlock()

	ips, err := r.lookupIPv4Cached(context.Background(), "cached.example.invalid")
	if err != nil || len(ips) != 1 || !ips[0].Equal(cachedIP) {
		t.Fatalf("expected cached IP %v, got ips=%v err=%v", cachedIP, ips, err)
	}
}

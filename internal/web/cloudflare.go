package web

import (
	"context"
	"sync"
	"time"

	"skiff/internal/laravel"
)

// Site pages say when a domain is behind Cloudflare's proxy, because it
// changes what HTTPS needs (see laravel.BehindCloudflare). The answer is
// cached for a few minutes so pages don't wait on DNS each time.

type cloudflareCache struct {
	mu sync.Mutex
	m  map[string]cloudflareEntry
}

type cloudflareEntry struct {
	proxied bool
	at      time.Time
}

const cloudflareTTL = 5 * time.Minute

func (s *Server) behindCloudflare(ctx context.Context, domain string) bool {
	if s.cfg.DryRun {
		return false
	}
	c := &s.cloudflare
	c.mu.Lock()
	if e, ok := c.m[domain]; ok && time.Since(e.at) < cloudflareTTL {
		c.mu.Unlock()
		return e.proxied
	}
	c.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	proxied := laravel.BehindCloudflare(ctx, domain)
	c.mu.Lock()
	if c.m == nil {
		c.m = map[string]cloudflareEntry{}
	}
	c.m[domain] = cloudflareEntry{proxied: proxied, at: time.Now()}
	c.mu.Unlock()
	return proxied
}

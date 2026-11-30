package web

import (
	"context"
	"errors"
	"net"
	"strings"
	"testing"

	"skiff/internal/laravel"
)

// A deployed site without HTTPS whose domain is behind Cloudflare's proxy
// warns about error 525 on its Overview, and its HTTPS card gives the
// Cloudflare steps instead of the plain checklist.
func TestSitePagesExplainCloudflare(t *testing.T) {
	proxied := true
	old := laravel.LookupIP
	laravel.LookupIP = func(_ context.Context, host string) ([]net.IP, error) {
		if proxied {
			return []net.IP{net.ParseIP("104.21.32.171"), net.ParseIP("172.67.153.22")}, nil
		}
		return nil, errors.New("no such host")
	}
	t.Cleanup(func() { laravel.LookupIP = old })

	s, _ := newFakeServer(t)
	site := laravelSiteWithDatabases(t, s)
	overview := siteGet(t, s, s.sitePage, site.ID)
	settings := siteGet(t, s, s.siteSettingsPage, site.ID)
	if !strings.Contains(overview, "error 525") {
		t.Error("overview doesn't warn about Cloudflare's 525")
	}
	for _, want := range []string{"behind Cloudflare's proxy", "turns grey (DNS only)", "Full (strict)"} {
		if !strings.Contains(settings, want) {
			t.Errorf("HTTPS card lacks %q", want)
		}
	}
	if strings.Contains(settings, "points at this server") {
		t.Error("HTTPS card still shows the plain A-record checklist")
	}

	// Not proxied (a fresh server, so nothing is cached): the usual checklist.
	proxied = false
	s2, _ := newFakeServer(t)
	site2 := laravelSiteWithDatabases(t, s2)
	if strings.Contains(siteGet(t, s2, s2.sitePage, site2.ID), "error 525") {
		t.Error("525 warning for a domain that isn't behind Cloudflare")
	}
	if !strings.Contains(siteGet(t, s2, s2.siteSettingsPage, site2.ID), "points at this server") {
		t.Error("plain checklist missing")
	}
}

package laravel

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strings"
)

// A domain behind Cloudflare's proxy (the orange cloud) resolves to
// Cloudflare's addresses, not the server's. Cloudflare then connects to the
// server itself, over HTTPS when the visitor used HTTPS: until the site has
// its own certificate, that connection is refused and visitors get
// Cloudflare's error 525. And Let's Encrypt's check goes through Cloudflare
// too, which fails if Cloudflare redirects it to HTTPS ("Always Use HTTPS").
// Skiff can't see the Cloudflare settings, but it can tell the domain is
// proxied and say what to do.

// cloudflareRanges are Cloudflare's published addresses
// (https://www.cloudflare.com/ips-v4 and ips-v6).
var cloudflareRanges = func() []netip.Prefix {
	var out []netip.Prefix
	for _, s := range []string{
		"173.245.48.0/20", "103.21.244.0/22", "103.22.200.0/22", "103.31.4.0/22",
		"141.101.64.0/18", "108.162.192.0/18", "190.93.240.0/20", "188.114.96.0/20",
		"197.234.240.0/22", "198.41.128.0/17", "162.158.0.0/15", "104.16.0.0/13",
		"104.24.0.0/14", "172.64.0.0/13", "131.0.72.0/22",
		"2400:cb00::/32", "2606:4700::/32", "2803:f800::/32", "2405:b500::/32",
		"2405:8100::/32", "2a06:98c0::/29", "2c0f:f248::/32",
	} {
		out = append(out, netip.MustParsePrefix(s))
	}
	return out
}()

// LookupIP resolves a domain. A var so tests don't depend on real DNS.
var LookupIP = func(ctx context.Context, host string) ([]net.IP, error) {
	return net.DefaultResolver.LookupIP(ctx, "ip", host)
}

// IsCloudflareIP reports whether ip is one of Cloudflare's addresses.
func IsCloudflareIP(ip net.IP) bool {
	a, ok := netip.AddrFromSlice(ip)
	if !ok {
		return false
	}
	a = a.Unmap()
	for _, p := range cloudflareRanges {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

// BehindCloudflare reports whether domain resolves to Cloudflare's proxy.
// Lookups that fail or time out count as no.
func BehindCloudflare(ctx context.Context, domain string) bool {
	ips, err := LookupIP(ctx, domain)
	if err != nil || len(ips) == 0 {
		return false
	}
	for _, ip := range ips {
		if !IsCloudflareIP(ip) {
			return false
		}
	}
	return true
}

// CloudflareCertSteps is how to get a first certificate for a proxied domain.
func CloudflareCertSteps(domain string) string {
	return fmt.Sprintf(`To get the certificate:
  1. In Cloudflare's DNS settings, click the orange cloud next to %[1]s so it turns grey (DNS only).
  2. Enable HTTPS here again.
  3. Turn the orange cloud back on, and set Cloudflare's SSL/TLS encryption mode to Full (strict).`, domain)
}

func cloudflareNote(w io.Writer, domain string) {
	fmt.Fprintf(w, `
%s is behind Cloudflare's proxy (the orange cloud), so these are Cloudflare's addresses.
Let's Encrypt checks the domain through Cloudflare, which works unless Cloudflare
redirects the check to HTTPS ("Always Use HTTPS"). If the certificate request fails:
%s

`, domain, "  "+strings.ReplaceAll(CloudflareCertSteps(domain), "\n", "\n  "))
}

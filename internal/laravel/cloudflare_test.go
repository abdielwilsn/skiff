package laravel

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"strings"
	"testing"

	"skiff/internal/executor"
	"skiff/internal/store"
)

// Tests never depend on real DNS.
func TestMain(m *testing.M) {
	LookupIP = func(context.Context, string) ([]net.IP, error) { return nil, errors.New("no DNS in tests") }
	os.Exit(m.Run())
}

func fakeDNS(t *testing.T, answers map[string][]string) {
	t.Helper()
	old := LookupIP
	LookupIP = func(_ context.Context, host string) ([]net.IP, error) {
		var out []net.IP
		for _, a := range answers[host] {
			out = append(out, net.ParseIP(a))
		}
		if len(out) == 0 {
			return nil, errors.New("no such host")
		}
		return out, nil
	}
	t.Cleanup(func() { LookupIP = old })
}

func TestBehindCloudflare(t *testing.T) {
	fakeDNS(t, map[string][]string{
		"proxied.example":   {"104.21.32.171", "172.67.153.22", "2606:4700:3030::6815:20ab"},
		"direct.example":    {"203.0.113.10"},
		"mixed.example":     {"104.21.32.171", "203.0.113.10"},
		"mapped-v4.example": {"::ffff:104.21.32.171"},
	})
	for domain, want := range map[string]bool{
		"proxied.example": true, "direct.example": false, "mixed.example": false,
		"mapped-v4.example": true, "missing.example": false,
	} {
		if got := BehindCloudflare(context.Background(), domain); got != want {
			t.Errorf("%s: got %v, want %v", domain, got, want)
		}
	}
}

// Enabling HTTPS for a proxied domain explains the Cloudflare steps, in the
// log and in the error when the certificate request fails.
func TestEnableHTTPSBehindCloudflare(t *testing.T) {
	fakeDNS(t, map[string][]string{"app.example.com": {"104.21.32.171"}})
	d := &Deployer{Exec: failingOn{"Missing Nginx config"}}
	var log strings.Builder
	site := siteForHTTPS()
	err := d.EnableHTTPS(context.Background(), &log, site, "")
	if err == nil {
		t.Fatal("certificate request should have failed")
	}
	for _, want := range []string{"behind Cloudflare's proxy", "turns grey (DNS only)", "Full (strict)"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error lacks %q:\n%v", want, err)
		}
		if !strings.Contains(log.String(), want) {
			t.Errorf("log lacks %q:\n%s", want, log.String())
		}
	}

	// Not proxied: no Cloudflare advice.
	fakeDNS(t, map[string][]string{"app.example.com": {"203.0.113.10"}})
	log.Reset()
	err = d.EnableHTTPS(context.Background(), &log, site, "")
	if err == nil || strings.Contains(err.Error()+log.String(), "Cloudflare") {
		t.Errorf("unexpected Cloudflare advice: %v\n%s", err, log.String())
	}
}

// failingOn runs nothing and fails the script that contains its marker.
type failingOn struct{ marker string }

func (f failingOn) Run(_ context.Context, script string, _ executor.Options, _ io.Writer) error {
	if strings.Contains(script, f.marker) {
		return errors.New("exit status 1")
	}
	return nil
}

func siteForHTTPS() store.Site {
	return store.Site{Domain: "app.example.com", Branch: "main", PHPVersion: "8.4", Kind: store.KindLaravel}
}

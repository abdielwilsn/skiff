package laravel

import (
	"strings"
	"testing"

	"skiff/internal/store"
)

func TestReverbEnv(t *testing.T) {
	fixed := func(n int) string { return strings.Repeat("k", n) }
	site := store.Site{ID: 3, Domain: "use.krave.ng", Kind: store.KindLaravel}

	// Moved from another server: credentials kept, address now the site's.
	in := "APP_NAME=Krave\nBROADCAST_CONNECTION=reverb\nREVERB_APP_ID=123456\nREVERB_APP_KEY=abc123\nREVERB_APP_SECRET=s3cret\nREVERB_HOST=\"0.0.0.0\"\nREVERB_PORT=8080\nREVERB_SCHEME=http\nVITE_REVERB_APP_KEY=\"${REVERB_APP_KEY}\"\n"
	out, changed, key, id := ReverbEnv(in, site, fixed)
	want := "APP_NAME=Krave\nBROADCAST_CONNECTION=reverb\nREVERB_APP_ID=123456\nREVERB_APP_KEY=abc123\nREVERB_APP_SECRET=s3cret\nREVERB_HOST=use.krave.ng\nREVERB_PORT=80\nREVERB_SCHEME=http\nVITE_REVERB_APP_KEY=\"${REVERB_APP_KEY}\"\n"
	if out != want || key != "abc123" || id != "123456" {
		t.Errorf("got:\n%s\nkey=%s id=%s", out, key, id)
	}
	if strings.Join(changed, ",") != "REVERB_HOST,REVERB_PORT" {
		t.Errorf("changed: %v", changed)
	}

	// With HTTPS: 443 and https. Running it again changes nothing.
	site.HTTPS = true
	out, changed, _, _ = ReverbEnv(out, site, fixed)
	if !strings.Contains(out, "REVERB_PORT=443\nREVERB_SCHEME=https\n") || len(changed) != 2 {
		t.Errorf("https: %v\n%s", changed, out)
	}
	if _, changed, _, _ = ReverbEnv(out, site, fixed); len(changed) != 0 {
		t.Errorf("second run changed %v", changed)
	}

	// Nothing set yet: credentials are generated and added at the end.
	out, changed, key, id = ReverbEnv("APP_NAME=Krave\n", site, fixed)
	if len(changed) != 6 || key != strings.Repeat("k", 20) || len(id) != 6 || !strings.HasSuffix(out, "REVERB_SCHEME=https\n") {
		t.Errorf("fresh: %v key=%s id=%s\n%s", changed, key, id, out)
	}
	if !strings.HasPrefix(out, "APP_NAME=Krave\nREVERB_APP_ID=") {
		t.Errorf("fresh layout:\n%s", out)
	}

	// A key with characters Nginx paths shouldn't carry is replaced.
	_, changed, key, _ = ReverbEnv("REVERB_APP_KEY=\"a b/c\"\n", site, fixed)
	if key != strings.Repeat("k", 20) || changed[1] != "REVERB_APP_KEY" {
		t.Errorf("bad key kept: %q %v", key, changed)
	}
}

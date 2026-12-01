package laravel

import (
	"context"
	"io"
	"strings"
	"testing"
)

func TestProvisionInstallsCatchAll(t *testing.T) {
	rec := &recorder{}
	d := &Deployer{Exec: rec}
	if err := d.Provision(context.Background(), io.Discard); err != nil {
		t.Fatal(err)
	}
	if len(rec.scripts) != 3 || !strings.Contains(rec.scripts[1], CatchAllNginxPath) || !strings.Contains(rec.scripts[2], gzipConfPath) {
		t.Fatalf("provisioning should finish by installing the catch-all and gzip; ran %d scripts", len(rec.scripts))
	}
	s := rec.scripts[1]
	for _, want := range []string{
		"listen 80 default_server;", "listen [::]:80 default_server;",
		"listen 443 ssl default_server;", "listen [::]:443 ssl default_server;",
		"return 444;", "ssl_reject_handshake on;", `rm -f "$LINK"`,
	} {
		if !strings.Contains(s, want) {
			t.Errorf("catch-all script lacks %q", want)
		}
	}
	// Its name mustn't be one a site's config could have.
	if strings.HasPrefix(CatchAllNginxPath, "/etc/nginx/sites-available/skiff-") {
		t.Error("catch-all config could collide with a site's")
	}
}

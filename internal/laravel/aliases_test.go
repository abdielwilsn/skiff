package laravel

import (
	"bytes"
	"context"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"skiff/internal/store"
)

func aliasSite(https bool) store.Site {
	return store.Site{Domain: "app.example.com", HTTPS: https, Kind: store.KindLaravel, PHPVersion: "8.4",
		Aliases: []store.Alias{{Domain: "example.com"}, {Domain: "www.example.com", Redirect: true}}}
}

func TestAliasesConfig(t *testing.T) {
	if got := AliasesConfig(store.Site{Domain: "a.com"}); got != "" {
		t.Errorf("no aliases: %q", got)
	}
	// Served aliases on plain HTTP live in the main server block only.
	if got := AliasesConfig(store.Site{Domain: "a.com", Aliases: []store.Alias{{Domain: "b.com"}}}); got != "" {
		t.Errorf("served alias without HTTPS needs no file: %q", got)
	}
	plain := AliasesConfig(aliasSite(false))
	for _, want := range []string{"server_name www.example.com;", "return 301 http://app.example.com$request_uri;"} {
		if !strings.Contains(plain, want) {
			t.Errorf("HTTP config lacks %q:\n%s", want, plain)
		}
	}
	if strings.Contains(plain, "443") || strings.Contains(plain, "server_name example.com") {
		t.Errorf("HTTP config has more than the redirect:\n%s", plain)
	}
	secure := AliasesConfig(aliasSite(true))
	for _, want := range []string{
		"server_name example.com;\n    location / {\n        return 301 https://$host$request_uri;",
		"server_name www.example.com;\n    location / {\n        return 301 https://app.example.com$request_uri;",
		"listen 443 ssl;", "ssl_certificate /etc/letsencrypt/live/app.example.com/fullchain.pem;",
	} {
		if !strings.Contains(secure, want) {
			t.Errorf("HTTPS config lacks %q:\n%s", want, secure)
		}
	}
	if strings.Count(secure, "listen 443") != 1 {
		t.Errorf("only redirects need their own HTTPS block:\n%s", secure)
	}
}

// certbotConfig is a site config as certbot leaves it: the original block
// moved to 443 and a new redirect block on port 80.
const certbotConfig = `server {
    server_name app.example.com;
    root /home/skiff/app.example.com/current/public;

    location / {
        try_files $uri $uri/ /index.php?$query_string;
    }

    listen 443 ssl; # managed by Certbot
    ssl_certificate /etc/letsencrypt/live/app.example.com/fullchain.pem; # managed by Certbot
}
server {
    if ($host = app.example.com) {
        return 301 https://$host$request_uri;
    } # managed by Certbot

    listen 80;
    server_name app.example.com;
    return 404; # managed by Certbot
}
`

func runServedNames(t *testing.T, conf, primary, names string) string {
	t.Helper()
	if _, err := exec.LookPath("awk"); err != nil {
		t.Skip("no awk")
	}
	f := filepath.Join(t.TempDir(), "site.conf")
	if err := os.WriteFile(f, []byte(conf), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", "-c", servedNamesScript)
	cmd.Env = append(os.Environ(), "CONF="+f, "PRIMARY="+primary, "NAMES="+names)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		t.Fatalf("%v: %s", err, errb.String())
	}
	return out.String()
}

func TestServedNamesOnlyTouchMainBlock(t *testing.T) {
	got := runServedNames(t, certbotConfig, "app.example.com", "example.com shop.example.com")
	if !strings.Contains(got, "    server_name app.example.com example.com shop.example.com;\n    root") {
		t.Errorf("main block not updated:\n%s", got)
	}
	if !strings.Contains(got, "    listen 80;\n    server_name app.example.com;\n    return 404;") {
		t.Errorf("certbot's redirect block changed:\n%s", got)
	}
	// And back: removing every alias restores the original exactly.
	if back := runServedNames(t, got, "app.example.com", ""); back != certbotConfig {
		t.Errorf("round trip changed the config:\n%s", back)
	}
	// The plain template has a single block.
	plain := NginxConfig(store.Site{Domain: "app.example.com", PHPVersion: "8.4", Kind: store.KindLaravel})
	if got := runServedNames(t, plain, "app.example.com", "www.example.com"); !strings.Contains(got, "server_name app.example.com www.example.com;") || strings.Count(got, "server_name") != 1 {
		t.Errorf("template not updated:\n%s", got)
	}
}

func TestApplyAliasesHTTPSExpandsCertificate(t *testing.T) {
	rec := &recorder{}
	d := &Deployer{Exec: rec}
	if err := d.ApplyAliases(context.Background(), &bytes.Buffer{}, aliasSite(true), "me@example.com"); err != nil {
		t.Fatal(err)
	}
	all := strings.Join(rec.scripts, "\n")
	for _, want := range []string{"'certonly' '--nginx'", "'--cert-name' 'app.example.com'", "'-d' 'app.example.com' '-d' 'example.com' '-d' 'www.example.com'", "NAMES='example.com'"} {
		if !strings.Contains(all, want) {
			t.Errorf("scripts lack %q", want)
		}
	}
	if strings.Contains(all, "--redirect") {
		t.Error("expanding the certificate must not let certbot edit Nginx")
	}
	rec2 := &recorder{}
	if err := (&Deployer{Exec: rec2}).ApplyAliases(context.Background(), &bytes.Buffer{}, aliasSite(false), ""); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.Join(rec2.scripts, "\n"), "certbot") {
		t.Error("plain HTTP site ran certbot")
	}
	bad := aliasSite(false)
	bad.Aliases = append(bad.Aliases, store.Alias{Domain: "x;rm -rf /"})
	if err := (&Deployer{Exec: &recorder{}}).ApplyAliases(context.Background(), &bytes.Buffer{}, bad, ""); err == nil {
		t.Error("unsafe alias accepted")
	}
}

func TestEnableHTTPSAddsAliasesAfterCertbot(t *testing.T) {
	old := LookupIP
	LookupIP = func(context.Context, string) ([]net.IP, error) { return nil, nil }
	t.Cleanup(func() { LookupIP = old })
	rec := &recorder{}
	if err := (&Deployer{Exec: rec}).EnableHTTPS(context.Background(), &bytes.Buffer{}, aliasSite(false), ""); err != nil {
		t.Fatal(err)
	}
	var order []string
	for _, s := range rec.scripts {
		switch {
		case strings.Contains(s, "NAMES=''"):
			order = append(order, "strip")
		case strings.Contains(s, "'--redirect'"):
			order = append(order, "certbot")
		case strings.Contains(s, "'certonly'"):
			order = append(order, "expand")
		}
	}
	if got := strings.Join(order, ","); !strings.HasPrefix(got, "strip,certbot") || !strings.Contains(got, "expand") {
		t.Errorf("order = %s; want the aliases out while certbot installs, then the certificate expanded", got)
	}
}

func TestDaemonUnits(t *testing.T) {
	rec := &recorder{}
	site := store.Site{Domain: "app.example.com", Kind: store.KindLaravel, PHPVersion: "8.4",
		Daemons: []store.Daemon{{Name: "horizon", Command: "php artisan horizon", Processes: 2}}}
	if err := (&Deployer{Exec: rec}).ApplyDaemons(context.Background(), &bytes.Buffer{}, site); err != nil {
		t.Fatal(err)
	}
	s := rec.scripts[0]
	for _, want := range []string{
		"skiff-app.example.com-daemon-", "$P$N@.service", "COUNT=2", "exec php artisan horizon",
		"ExecStart=/usr/local/lib/skiff/app.example.com-daemon-horizon.sh", "User=skiff", "/opt/skiff/php/8.4",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("daemon script lacks %q", want)
		}
	}
	if strings.Contains(s, "env-exec") {
		t.Error("Laravel daemons don't need the .env loaded for them")
	}
	site.Kind, site.PHPVersion = store.KindNode, ""
	rec = &recorder{}
	if err := (&Deployer{Exec: rec}).ApplyDaemons(context.Background(), &bytes.Buffer{}, site); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(rec.scripts[0], "ExecStart=/usr/local/bin/skiff env-exec $SITE/shared/.env /usr/local/lib/skiff/") {
		t.Error("Node daemons should get the site's .env")
	}
	for _, bad := range []store.Daemon{{Name: "Bad Name", Command: "x", Processes: 1}, {Name: "ok", Command: "a\nb", Processes: 1}, {Name: "ok", Command: "x", Processes: 0}, {Name: "ok", Command: "x", Processes: 11}} {
		site.Daemons = []store.Daemon{bad}
		if err := (&Deployer{Exec: &recorder{}}).ApplyDaemons(context.Background(), &bytes.Buffer{}, site); err == nil {
			t.Errorf("accepted %+v", bad)
		}
	}
}

func TestParsePorts(t *testing.T) {
	got, err := ParsePorts("8080, 3000/udp\n6000:6100/tcp 8080")
	if err != nil || strings.Join(got, " ") != "8080 3000/udp 6000:6100/tcp" {
		t.Errorf("ParsePorts = %v, %v", got, err)
	}
	for _, bad := range []string{"0", "70000", "80/sctp", "6000:6100", "100:50/tcp", "22; rm -rf /", "$(id)"} {
		if _, err := ParsePorts(bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestMaintenance(t *testing.T) {
	rec := &recorder{}
	d := &Deployer{Exec: rec}
	lara := store.Site{Domain: "app.example.com", Kind: store.KindLaravel, PHPVersion: "8.4"}
	if err := d.SetMaintenance(context.Background(), &bytes.Buffer{}, lara, "abcdef0123456789abcdef01"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(rec.scripts[0], "php artisan down --secret=abcdef0123456789abcdef01") {
		t.Errorf("Laravel: %s", rec.scripts[0])
	}
	if err := d.SetMaintenance(context.Background(), &bytes.Buffer{}, lara, "bad secret;"); err == nil {
		t.Error("unsafe secret accepted")
	}
	block := maintenanceBlock("abcdef0123456789abcdef01")
	for _, want := range []string{"return 503;", "location = /abcdef0123456789abcdef01", "error_page 503 @skiff_maintenance;", "acme-challenge"} {
		if !strings.Contains(block, want) {
			t.Errorf("Nginx block lacks %q", want)
		}
	}
	// It sits inside a single-quoted Nginx string.
	if strings.ContainsAny(maintenancePage, "'{}$") {
		t.Error("maintenance page has characters that break the Nginx block")
	}
}

func TestResetDeployScriptMatchesKind(t *testing.T) {
	if got := ResetDeployScript(store.Site{Kind: store.KindStatic}); strings.Contains(got, "composer") || got != DefaultJSDeployScript {
		t.Error("static site reset to the Laravel script")
	}
	if got := ResetDeployScript(store.Site{Kind: store.KindLaravel}); got != DefaultDeployScript {
		t.Error("Laravel default changed")
	}
	if got := ResetDeployScript(store.Site{Kind: store.KindPython, StartCommand: "uvicorn main:app"}); got != pythonDeployScript("uvicorn") {
		t.Error("FastAPI app lost uvicorn")
	}
}

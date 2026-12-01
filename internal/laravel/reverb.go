package laravel

import (
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"math/big"
	"regexp"
	"strconv"
	"strings"

	"skiff/internal/dotenv"
	"skiff/internal/executor"
	"skiff/internal/shell"
	"skiff/internal/store"
)

// Laravel Reverb (websockets) for a Laravel site. Reverb runs as the unit
// skiff-<domain>-reverb.service on 127.0.0.1:<site.ReverbPort()>, from the
// live release, and Nginx passes the site's two Reverb paths to it:
//
//	/app/<REVERB_APP_KEY>     the websocket browsers connect to
//	/apps/<REVERB_APP_ID>/…   the HTTP API the app sends events to
//
// Only those exact paths, read from the site's .env, so the app's own routes
// (an /app/dashboard, say) are never caught. The .env's REVERB_HOST, _PORT
// and _SCHEME point at the site's own domain (443/https once it has a
// certificate), which is how both the browser (through the VITE_REVERB_*
// variables, built into the front end on deploy) and the app reach Reverb.

var (
	reverbKeyRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,100}$`)
	reverbIDRe  = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
)

func reverbUnit(domain string) string { return unitPrefix(domain) + "-reverb.service" }

const (
	reverbBegin = "# skiff:reverb begin (managed by Skiff)"
	reverbEnd   = "# skiff:reverb end"
)

// ReverbEnv brings the Reverb settings in .env in line with the site:
// missing app credentials are generated, and REVERB_HOST, REVERB_PORT and
// REVERB_SCHEME point at the site's domain. It returns the new content, the
// names of the variables it set, and the app's key and id.
func ReverbEnv(content string, site store.Site, newSecret func(n int) string) (string, []string, string, string) {
	vals := map[string]string{}
	if pairs, err := dotenv.Parse(strings.NewReader(content)); err == nil {
		for _, kv := range pairs {
			vals[kv[0]] = kv[1]
		}
	}
	want := map[string]string{}
	order := []string{"REVERB_APP_ID", "REVERB_APP_KEY", "REVERB_APP_SECRET", "REVERB_HOST", "REVERB_PORT", "REVERB_SCHEME"}
	if !reverbIDRe.MatchString(vals["REVERB_APP_ID"]) {
		n, _ := rand.Int(rand.Reader, big.NewInt(900000))
		want["REVERB_APP_ID"] = strconv.FormatInt(n.Int64()+100000, 10)
	}
	if !reverbKeyRe.MatchString(vals["REVERB_APP_KEY"]) {
		want["REVERB_APP_KEY"] = newSecret(20)
	}
	if strings.TrimSpace(vals["REVERB_APP_SECRET"]) == "" {
		want["REVERB_APP_SECRET"] = newSecret(20)
	}
	port, scheme := "80", "http"
	if site.HTTPS {
		port, scheme = "443", "https"
	}
	want["REVERB_HOST"], want["REVERB_PORT"], want["REVERB_SCHEME"] = site.Domain, port, scheme

	var changed []string
	lines := strings.Split(content, "\n")
	for _, k := range order {
		v, ok := want[k]
		if !ok || vals[k] == v {
			continue
		}
		changed = append(changed, k)
		line := k + "=" + quoteEnv(v)
		found := false
		for i, l := range lines {
			if m := envLineRe.FindStringSubmatch(l); m != nil && m[2] == k {
				lines[i], found = line, true
			}
		}
		if !found {
			// After the other REVERB_ lines if there are any, else at the end.
			at := len(lines)
			for i, l := range lines {
				if m := envLineRe.FindStringSubmatch(l); m != nil && strings.HasPrefix(m[2], "REVERB_") {
					at = i + 1
				}
			}
			if at == len(lines) && len(lines) > 0 && lines[len(lines)-1] == "" {
				at = len(lines) - 1
			}
			lines = append(lines[:at], append([]string{line}, lines[at:]...)...)
		}
		vals[k] = v
	}
	return strings.Join(lines, "\n"), changed, vals["REVERB_APP_KEY"], vals["REVERB_APP_ID"]
}

// quoteEnv quotes a value if it needs it.
func quoteEnv(v string) string {
	if v == "" || strings.ContainsAny(v, " #\"'$\\`") {
		return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`, `$`, `\$`, "`", "\\`").Replace(v) + `"`
	}
	return v
}

// reverbSecret is a random lowercase alphanumeric string, like Reverb's own.
func reverbSecret(n int) string {
	const chars = "abcdefghijklmnopqrstuvwxyz0123456789"
	b := make([]byte, n)
	for i := range b {
		x, _ := rand.Int(rand.Reader, big.NewInt(int64(len(chars))))
		b[i] = chars[x.Int64()]
	}
	return string(b)
}

// SyncReverbEnv applies ReverbEnv to the site's .env. It reports whether
// anything the front end is built with changed (it then needs a deploy), and
// the app's key and id.
func (d *Deployer) SyncReverbEnv(ctx context.Context, w io.Writer, site store.Site) (bool, string, string, error) {
	content, err := d.ReadEnv(ctx, site)
	if err != nil {
		return false, "", "", fmt.Errorf("read .env: %w", err)
	}
	next, changed, key, id := ReverbEnv(content, site, reverbSecret)
	if len(changed) == 0 {
		return false, key, id, nil
	}
	step(w, "Pointing Reverb's settings in .env at %s", site.Domain)
	if err := d.WriteEnv(ctx, site, next); err != nil {
		return false, "", "", fmt.Errorf("write .env: %w", err)
	}
	fmt.Fprintf(w, "Set %s\n", strings.Join(changed, ", "))
	return true, key, id, nil
}

// ServeReverb runs Reverb for the site and passes its paths through Nginx,
// or, when site.Reverb is off, stops it and removes the paths.
func (d *Deployer) ServeReverb(ctx context.Context, w io.Writer, site store.Site, key, id string) error {
	if !site.IsLaravel() {
		return fmt.Errorf("Reverb is for Laravel sites")
	}
	on := site.Reverb
	if on && (!reverbKeyRe.MatchString(key) || !reverbIDRe.MatchString(id)) {
		return fmt.Errorf("REVERB_APP_KEY or REVERB_APP_ID in .env is missing or has unexpected characters")
	}
	q := shell.Quote
	if on {
		step(w, "Starting Reverb on 127.0.0.1:%d", site.ReverbPort())
		check := locate(site.Domain) + `[ -f "$APP/vendor/laravel/reverb/composer.json" ] || {
    echo "Reverb isn't installed in this app. Add it in your project with:" >&2
    echo "  php artisan install:broadcasting --reverb" >&2
    echo "then commit, push and deploy." >&2
    exit 1
}`
		if err := d.run(ctx, w, check, executor.Options{User: SiteUser}); err != nil {
			return err
		}
		unit := locate(site.Domain) + fmt.Sprintf(`U=%[1]s
cat > %[2]s/$U <<EOF
# Managed by Skiff
[Unit]
Description=Skiff Reverb (websockets) for %[3]s
After=network.target

[Service]
Type=simple
User=%[4]s
Group=%[4]s
WorkingDirectory=$APP
Environment=PATH=%[5]s
ExecStart=/usr/bin/env php artisan reverb:start --host=127.0.0.1 --port=%[6]d
Restart=always
RestartSec=3
# Reverb exits with 143 when stopped (SIGTERM) after closing connections.
SuccessExitStatus=143
LimitNOFILE=10000

[Install]
WantedBy=multi-user.target
EOF
systemctl daemon-reload
systemctl enable "$U" >/dev/null 2>&1
systemctl restart "$U"
for i in $(seq 1 40); do
    if (exec 3<>/dev/tcp/127.0.0.1/%[6]d) 2>/dev/null; then echo "Reverb is running"; exit 0; fi
    sleep 0.5
done
echo "Reverb didn't start listening on port %[6]d. Last log lines:" >&2
journalctl -u "$U" -n 25 --no-pager -o cat >&2 || true
exit 1`, reverbUnit(site.Domain), unitDir, site.Domain, SiteUser, runtimePath(site), site.ReverbPort())
		if err := d.run(ctx, w, unit, executor.Options{}); err != nil {
			return err
		}
	} else {
		step(w, "Stopping Reverb")
		stop := fmt.Sprintf(`systemctl disable --now %[1]s >/dev/null 2>&1 || true
rm -f %[2]s/%[1]s
systemctl daemon-reload
systemctl reset-failed %[1]s 2>/dev/null || true
echo "Stopped"`, q(reverbUnit(site.Domain)), unitDir)
		if err := d.run(ctx, w, stop, executor.Options{}); err != nil {
			return err
		}
	}
	return d.reverbNginx(ctx, w, site, key, id)
}

// reverbNginx puts the Reverb locations into the site's Nginx config (before
// its "location / {"), replacing an earlier copy, or removes them.
func (d *Deployer) reverbNginx(ctx context.Context, w io.Writer, site store.Site, key, id string) error {
	block := ""
	if site.Reverb {
		proxy := fmt.Sprintf(`        proxy_http_version 1.1;
        proxy_set_header Host $http_host;
        proxy_set_header Scheme $scheme;
        proxy_set_header SERVER_PORT $server_port;
        proxy_set_header REMOTE_ADDR $remote_addr;
        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
        proxy_set_header Upgrade $http_upgrade;
        proxy_set_header Connection "Upgrade";
        proxy_read_timeout 3600s;
        proxy_pass http://127.0.0.1:%d;`, site.ReverbPort())
		block = fmt.Sprintf(`    %s
    location = /app/%s {
%s
    }
    location ^~ /apps/%s/ {
%s
    }
    %s
`, reverbBegin, key, proxy, id, proxy, reverbEnd)
	}
	if site.Reverb {
		step(w, "Passing /app/%s and /apps/%s/ to Reverb in Nginx", key, id)
	}
	return d.setNginxBlock(ctx, w, NginxConfigPath(site.Domain), reverbBegin, reverbEnd, block, "Reverb's paths")
}

// setNginxBlock puts block (a marked block of directives, begin and end
// lines included) into the Nginx config conf before its first
// "location / {", replacing an earlier copy, or removes it when block is "".
// Nginx is reloaded only if the file changed; a config Nginx rejects is put
// back as it was. what names the block in messages.
func (d *Deployer) setNginxBlock(ctx context.Context, w io.Writer, conf, begin, end, block, what string) error {
	q := shell.Quote
	script := fmt.Sprintf(`CONF=%[1]s
export SKIFF_BLOCK="$(cat)"
if [ ! -f "$CONF" ]; then
    [ -z "$SKIFF_BLOCK" ] && exit 0
    echo "No Nginx config yet; deploy the site first." >&2
    exit 1
fi
TMP="$(mktemp)"
BAK="$(mktemp)"
trap 'rm -f "$TMP" "$BAK"' EXIT
set +e
awk -v begin=%[2]s -v end=%[3]s '
    index($0, begin) { skip = 1; next }
    skip && index($0, end) { skip = 0; next }
    skip { next }
    ENVIRON["SKIFF_BLOCK"] != "" && !done && $0 ~ /^[[:space:]]*location \/ \{/ { print ENVIRON["SKIFF_BLOCK"]; done = 1 }
    { print }
    END { if (ENVIRON["SKIFF_BLOCK"] != "" && !done) exit 3 }
' "$CONF" > "$TMP"
rc=$?
set -e
if [ "$rc" = 3 ]; then echo "Couldn't find \"location / {\" in $CONF to add %[4]s before." >&2; exit 1; fi
[ "$rc" = 0 ] || exit 1
if ! cmp -s "$TMP" "$CONF"; then
    cp "$CONF" "$BAK"
    cat "$TMP" > "$CONF"
    if ! nginx -t; then
        cat "$BAK" > "$CONF"
        echo "Nginx rejected the change; put $CONF back as it was." >&2
        exit 1
    fi
    service nginx reload
    echo "Updated $CONF"
fi`, q(conf), q(begin), q(end), what)
	return d.run(ctx, w, script, executor.Options{Stdin: strings.NewReader(block)})
}

// EnableReverb sets up Reverb for a deployed site: .env, the service and
// Nginx. It reports whether the front end needs building again (a deploy)
// to connect to it.
func (d *Deployer) EnableReverb(ctx context.Context, w io.Writer, site store.Site) (bool, error) {
	site.Reverb = true
	rebuild, key, id, err := d.SyncReverbEnv(ctx, w, site)
	if err != nil {
		return false, err
	}
	return rebuild, d.ServeReverb(ctx, w, site, key, id)
}

// RefreshReverb re-applies a Reverb site's settings after something they
// depend on changed (a deploy, HTTPS, the domain), and restarts it to load
// the live release.
func (d *Deployer) RefreshReverb(ctx context.Context, w io.Writer, site store.Site) (bool, error) {
	if !site.Reverb || !site.IsLaravel() {
		return false, nil
	}
	rebuild, key, id, err := d.SyncReverbEnv(ctx, w, site)
	if err != nil {
		return false, err
	}
	return rebuild, d.ServeReverb(ctx, w, site, key, id)
}

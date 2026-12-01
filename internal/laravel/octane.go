package laravel

import (
	"context"
	"fmt"
	"io"

	"skiff/internal/executor"
	"skiff/internal/shell"
	"skiff/internal/store"
)

// Laravel Octane, opt-in per site. Octane boots the app once and keeps it in
// memory, so requests skip Laravel's bootstrap. Skiff runs it with
// FrankenPHP (Octane's default server) as skiff-<domain>-octane.service on
// 127.0.0.1:<site.OctanePort()>, from the live release, and points the
// site's index.php location at it in Nginx, ahead of PHP-FPM's.
//
// PHP-FPM stays configured as the fallback: if Octane is restarting (on
// every deploy), crashed or not started, Nginx hands the request to PHP-FPM
// instead of showing an error. Static files are still served by Nginx.
//
// FrankenPHP is a single static binary with its own PHP build (current PHP,
// common extensions included); Skiff installs it once, in /usr/local/bin.

const frankenPHPBin = "/usr/local/bin/frankenphp"

func octaneUnit(domain string) string { return unitPrefix(domain) + "-octane.service" }

const (
	octaneBegin = "# skiff:octane begin (managed by Skiff)"
	octaneEnd   = "# skiff:octane end"
)

// installFrankenPHP downloads FrankenPHP if it isn't there: the glibc
// build, which FrankenPHP recommends for production (its fully static musl
// build is noticeably slower), or the static one where the glibc build
// doesn't run.
const installFrankenPHP = `BIN=` + frankenPHPBin + `
if [ ! -x "$BIN" ]; then
    case "$(uname -m)" in
        x86_64|amd64) A=x86_64 ;;
        aarch64|arm64) A=aarch64 ;;
        *) echo "FrankenPHP has no build for $(uname -m)." >&2; exit 1 ;;
    esac
    TMP="$(mktemp "$BIN.XXXXXX")"
    trap 'rm -f "$TMP"' EXIT
    URL="https://github.com/php/frankenphp/releases/latest/download/frankenphp-linux-$A"
    echo "Downloading FrankenPHP (about 170 MB, once per server)"
    if curl -fsSL --retry 3 -o "$TMP" "$URL-gnu" && chmod 755 "$TMP" && "$TMP" version >/dev/null 2>&1; then
        :
    else
        echo "The glibc build doesn't run here; using the static build."
        curl -fsSL --retry 3 -o "$TMP" "$URL"
        chmod 755 "$TMP"
        "$TMP" version >/dev/null
    fi
    mv -f "$TMP" "$BIN"
fi
echo "$("$BIN" version | head -n1)"`

// octaneBlock routes index.php to Octane, falling back to PHP-FPM.
func octaneBlock(site store.Site) string {
	return fmt.Sprintf(`    %[1]s
    location ~ ^/index\.php(/|$) {
        proxy_http_version 1.1;
        proxy_set_header Host $http_host;
        proxy_set_header X-Real-IP $remote_addr;
        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
        proxy_set_header X-Forwarded-Proto $scheme;
        proxy_set_header X-Forwarded-Host $host;
        proxy_set_header X-Forwarded-Port $server_port;
        proxy_set_header Connection "";
        proxy_buffer_size 64k;
        proxy_buffers 16 32k;
        proxy_read_timeout 120s;
        proxy_pass http://127.0.0.1:%[3]d$request_uri;
        # Octane restarting or down: PHP-FPM answers instead.
        error_page 502 503 504 = @skiff_fpm;
    }
    location @skiff_fpm {
        fastcgi_pass unix:%[4]s;
        include fastcgi_params;
        fastcgi_param SCRIPT_FILENAME $realpath_root/index.php;
        fastcgi_param SCRIPT_NAME /index.php;
        fastcgi_hide_header X-Powered-By;
        fastcgi_buffer_size 64k;
        fastcgi_buffers 16 32k;
    }
    %[2]s
`, octaneBegin, octaneEnd, site.OctanePort(), fpmSocket(site.PHPVersion))
}

// ServeOctane starts Octane for the site and routes PHP requests to it, or,
// when site.Octane is off, routes them back to PHP-FPM and stops it.
func (d *Deployer) ServeOctane(ctx context.Context, w io.Writer, site store.Site) error {
	if !site.IsLaravel() {
		return fmt.Errorf("Octane is for Laravel sites")
	}
	conf := NginxConfigPath(site.Domain)
	if !site.Octane {
		step(w, "Sending PHP requests back to PHP-FPM")
		if err := d.setNginxBlock(ctx, w, conf, octaneBegin, octaneEnd, "", "Octane"); err != nil {
			return err
		}
		step(w, "Stopping Octane")
		stop := fmt.Sprintf(`systemctl disable --now %[1]s >/dev/null 2>&1 || true
rm -f %[2]s/%[1]s
systemctl daemon-reload
systemctl reset-failed %[1]s 2>/dev/null || true
echo "Stopped"`, shell.Quote(octaneUnit(site.Domain)), unitDir)
		return d.run(ctx, w, stop, executor.Options{})
	}

	check := locate(site.Domain) + `[ -f "$APP/vendor/laravel/octane/composer.json" ] || {
    echo "Octane isn't installed in this app. Add it in your project with:" >&2
    echo "  composer require laravel/octane" >&2
    echo "  php artisan octane:install --server=frankenphp" >&2
    echo "then commit, push and deploy." >&2
    exit 1
}`
	if err := d.run(ctx, w, check, executor.Options{User: SiteUser}); err != nil {
		return err
	}
	step(w, "Checking FrankenPHP")
	if err := d.run(ctx, w, installFrankenPHP, executor.Options{}); err != nil {
		return fmt.Errorf("install FrankenPHP: %w", err)
	}
	if err := d.startOctane(ctx, w, site); err != nil {
		return err
	}
	step(w, "Sending PHP requests to Octane (PHP-FPM as the fallback)")
	return d.setNginxBlock(ctx, w, conf, octaneBegin, octaneEnd, octaneBlock(site), "Octane's routing")
}

// startOctane writes the unit and (re)starts it in the live release, waiting
// until it answers.
func (d *Deployer) startOctane(ctx context.Context, w io.Writer, site store.Site) error {
	step(w, "Starting Octane (FrankenPHP) on 127.0.0.1:%d", site.OctanePort())
	unit := locate(site.Domain) + fmt.Sprintf(`U=%[1]s
# Octane's own Caddyfile, plus "default_bind": Caddy otherwise listens on
# every address, which would let anyone reach Octane without Nginx.
CADDY="$SITE/shared/.skiff-octane.Caddyfile"
STUB="$APP/vendor/laravel/octane/src/Commands/stubs/Caddyfile"
runuser -u %[4]s -- awk '
    { print }
    !done && index($0, "{$CADDY_GLOBAL_OPTIONS}") { print "\tdefault_bind 127.0.0.1"; done = 1 }
    END { exit !done }
' "$STUB" > "$CADDY.tmp" || { rm -f "$CADDY.tmp"; echo "Couldn't adapt Octane's Caddyfile ($STUB) to listen on 127.0.0.1 only." >&2; exit 1; }
mv -f "$CADDY.tmp" "$CADDY"
cat > %[2]s/$U <<EOF
# Managed by Skiff
[Unit]
Description=Skiff Octane (FrankenPHP) for %[3]s
After=network.target

[Service]
Type=simple
User=%[4]s
Group=%[4]s
WorkingDirectory=$APP
Environment=PATH=%[5]s
ExecStart=/usr/bin/env php artisan octane:start --server=frankenphp --host=127.0.0.1 --port=%[6]d --admin-port=%[7]d --max-requests=500 --caddyfile=$CADDY
Restart=always
RestartSec=3
SuccessExitStatus=143
TimeoutStopSec=30

[Install]
WantedBy=multi-user.target
EOF
systemctl daemon-reload
systemctl enable "$U" >/dev/null 2>&1
systemctl restart "$U"
for i in $(seq 1 120); do
    if (exec 3<>/dev/tcp/127.0.0.1/%[6]d) 2>/dev/null; then echo "Octane is running"; exit 0; fi
    sleep 0.5
done
echo "Octane didn't start listening on port %[6]d. Last log lines:" >&2
journalctl -u "$U" -n 30 --no-pager -o cat >&2 || true
exit 1`, octaneUnit(site.Domain), unitDir, site.Domain, SiteUser, runtimePath(site), site.OctanePort(), site.OctaneAdminPort())
	return d.run(ctx, w, unit, executor.Options{})
}

// RefreshOctane restarts a site's Octane on the live release and keeps its
// Nginx routing current, after a deploy, rollback, .env change or command.
// A failure is reported, not returned: PHP-FPM serves the site meanwhile.
func (d *Deployer) RefreshOctane(ctx context.Context, w io.Writer, site store.Site) {
	if !site.Octane || !site.IsLaravel() {
		return
	}
	if err := d.startOctane(ctx, w, site); err != nil {
		fmt.Fprintf(w, "\nOctane didn't start (%v). PHP-FPM is serving the site until it does.\n", err)
	}
	if err := d.setNginxBlock(ctx, w, NginxConfigPath(site.Domain), octaneBegin, octaneEnd, octaneBlock(site), "Octane's routing"); err != nil {
		fmt.Fprintf(w, "Couldn't update Octane's routing in Nginx: %v\n", err)
	}
}

package laravel

import (
	"context"
	"fmt"
	"io"
	"regexp"
	"strings"

	"skiff/internal/executor"
	"skiff/internal/store"
)

// Maintenance mode. Visitors get a "back soon" page with status 503 (so
// search engines keep the site's pages), while whoever opens the secret
// bypass link (https://domain/<secret>) gets a cookie that lets them use the
// site as usual, to check a fix before opening up again.
//
//   - Laravel sites use Laravel's own: php artisan down --secret=…, with the
//     app's 503 page (resources/views/errors/503.blade.php if it has one).
//     Queue workers pause while it's down. The state lives in shared storage,
//     so it survives deploys.
//   - Other sites get it from Nginx: a marked block in the site's config.

const (
	maintBegin = "# skiff:maintenance begin (managed by Skiff)"
	maintEnd   = "# skiff:maintenance end"
)

var maintSecretRe = regexp.MustCompile(`^[a-z0-9]{16,64}$`)

// ValidMaintenanceSecret accepts the bypass secrets Skiff generates.
func ValidMaintenanceSecret(s string) bool { return maintSecretRe.MatchString(s) }

// maintenancePage is what Nginx shows while a non-Laravel site is down. No
// braces anywhere: it sits inside an Nginx block.
const maintenancePage = `<!doctype html><html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><meta name="robots" content="noindex"><title>Back soon</title></head>` +
	`<body style="margin:0;min-height:100vh;display:grid;place-items:center;font-family:system-ui,-apple-system,Segoe UI,sans-serif;background:#fafafa;color:#18181b">` +
	`<main style="text-align:center;padding:24px;max-width:440px"><h1 style="font-size:26px;margin:0 0 10px">We&#39;ll be back soon</h1>` +
	`<p style="color:#52525b;line-height:1.6;margin:0">This site is down for a little maintenance. Please try again in a few minutes.</p></main></body></html>`

// maintenanceBlock is the Nginx side of maintenance mode for a site that
// isn't Laravel.
func maintenanceBlock(secret string) string {
	return fmt.Sprintf(`    %[1]s
    set $skiff_down 1;
    if ($cookie_skiff_bypass = "%[3]s") { set $skiff_down 0; }
    if ($uri = "/%[3]s") { set $skiff_down 0; }
    if ($request_uri ~ "^/\.well-known/acme-challenge/") { set $skiff_down 0; }
    if ($skiff_down) { return 503; }
    location = /%[3]s {
        add_header Set-Cookie "skiff_bypass=%[3]s; Path=/; Max-Age=43200; HttpOnly; SameSite=Lax" always;
        return 302 /;
    }
    error_page 503 @skiff_maintenance;
    location @skiff_maintenance {
        default_type text/html;
        add_header Retry-After 300 always;
        add_header Cache-Control "no-store" always;
        return 503 '%[4]s';
    }
    %[2]s
`, maintBegin, maintEnd, secret, maintenancePage)
}

// SetMaintenance puts the site into maintenance mode with the given bypass
// secret, or brings it back up (secret "").
func (d *Deployer) SetMaintenance(ctx context.Context, w io.Writer, site store.Site, secret string) error {
	if secret != "" && !ValidMaintenanceSecret(secret) {
		return fmt.Errorf("invalid maintenance secret")
	}
	if site.IsLaravel() {
		if secret == "" {
			step(w, "Bringing %s back up", site.Domain)
			return d.run(ctx, w, withPHP(site.PHPVersion, locate(site.Domain)+`cd "$APP"
php artisan up`), executor.Options{User: SiteUser})
		}
		step(w, "Putting %s into maintenance mode", site.Domain)
		// --retry tells browsers and crawlers when to come back.
		return d.run(ctx, w, withPHP(site.PHPVersion, locate(site.Domain)+fmt.Sprintf(`cd "$APP"
php artisan down --secret=%s --retry=60`, secret)), executor.Options{User: SiteUser})
	}
	if secret == "" {
		step(w, "Bringing %s back up", site.Domain)
	} else {
		step(w, "Putting %s into maintenance mode", site.Domain)
	}
	return d.maintenanceNginx(ctx, w, site, secret)
}

func (d *Deployer) maintenanceNginx(ctx context.Context, w io.Writer, site store.Site, secret string) error {
	block := ""
	if secret != "" {
		block = maintenanceBlock(secret)
	}
	return d.setNginxBlock(ctx, w, NginxConfigPath(site.Domain), maintBegin, maintEnd, block, "maintenance mode")
}

// MaintenanceActive reports whether a Laravel site is down for maintenance
// (it can also be changed with "php artisan up/down" from Commands).
func (d *Deployer) MaintenanceActive(ctx context.Context, site store.Site) (bool, error) {
	var out strings.Builder
	script := locate(site.Domain) + `if [ -f "$APP/storage/framework/down" ]; then echo down; else echo up; fi`
	if err := d.Exec.Run(ctx, script, executor.Options{User: SiteUser}, &out); err != nil {
		return false, err
	}
	return strings.TrimSpace(out.String()) == "down", nil
}

package laravel

import (
	"context"
	"fmt"
	"io"
	"os"

	"skiff/internal/executor"
	"skiff/internal/store"
)

// Two Nginx settings that make every site faster to load:
//
//   - gzip for text responses. Ubuntu's nginx.conf turns gzip on but only
//     for HTML; CSS, JavaScript, JSON and SVG go out uncompressed.
//   - Long browser caching for Vite's build output (/build/ on Laravel
//     sites). Its file names change whenever their content does, so a
//     browser can keep them for a year and still get new ones after a deploy.

const gzipConfPath = "/etc/nginx/conf.d/skiff-gzip.conf"

// gzipScript writes the gzip settings. If nginx.conf already sets them (by
// hand), Nginx rejects the duplicates; the file then only notes that, so it
// isn't tried again.
const gzipScript = `if ! command -v nginx >/dev/null 2>&1 || [ ! -d /etc/nginx/conf.d ]; then
    echo "Nginx isn't installed yet; skipping."
    exit 0
fi
CONF=` + gzipConfPath + `
cat > "$CONF" <<'EOF'
# Managed by Skiff: compress text responses, not only HTML.
gzip_vary on;
gzip_proxied any;
gzip_comp_level 5;
gzip_min_length 256;
gzip_types text/plain text/css text/xml text/javascript application/javascript application/json application/ld+json application/manifest+json application/xml application/rss+xml application/atom+xml image/svg+xml font/ttf font/otf application/vnd.ms-fontobject;
EOF
if ! OUT="$(nginx -t 2>&1)"; then
    if echo "$OUT" | grep -q 'directive is duplicate'; then
        echo "# gzip is already configured in nginx.conf; Skiff leaves it to that." > "$CONF"
        echo "gzip is already configured in nginx.conf; leaving it as it is."
    else
        rm -f "$CONF"
        echo "$OUT" >&2
        echo "Nginx didn't accept the gzip settings; left Nginx as it was." >&2
        exit 1
    fi
fi
nginx -t
service nginx reload
echo "Text responses (CSS, JavaScript, JSON, SVG…) are now compressed."`

// EnsureGzip turns on gzip for text responses (see above).
func (d *Deployer) EnsureGzip(ctx context.Context, w io.Writer) error {
	step(w, "Compressing text responses (gzip)")
	return d.run(ctx, w, gzipScript, executor.Options{})
}

// NeedsGzip reports whether Nginx is set up here but the gzip settings
// aren't.
func NeedsGzip() bool {
	if _, err := os.Stat("/etc/nginx/conf.d"); err != nil {
		return false
	}
	if _, err := os.Stat("/etc/nginx/sites-enabled"); err != nil {
		return false
	}
	_, err := os.Stat(gzipConfPath)
	return os.IsNotExist(err)
}

const (
	assetsBegin = "# skiff:assets begin (managed by Skiff)"
	assetsEnd   = "# skiff:assets end"
)

// assetsBlock lets browsers keep a Laravel site's Vite build for a year.
const assetsBlock = `    ` + assetsBegin + `
    location ^~ /build/ {
        expires 1y;
        add_header Cache-Control "public, immutable";
        add_header X-Content-Type-Options "nosniff";
        access_log off;
        try_files $uri =404;
    }
    ` + assetsEnd + `
`

// restoreNginxExtras puts back what Skiff adds to a site's Nginx config
// after the config was rewritten from the template (HTTPS removed, domain
// changed): caching for /build/, Octane's routing, maintenance mode and the
// site's other domains. Failures are reported, not returned.
func (d *Deployer) restoreNginxExtras(ctx context.Context, w io.Writer, site store.Site) {
	if err := d.cacheAssets(ctx, w, site); err != nil {
		fmt.Fprintf(w, "Couldn't add caching for /build/: %v\n", err)
	}
	if site.Octane && site.IsLaravel() {
		if err := d.setNginxBlock(ctx, w, NginxConfigPath(site.Domain), octaneBegin, octaneEnd, octaneBlock(site), "Octane's routing"); err != nil {
			fmt.Fprintf(w, "Couldn't restore Octane's routing: %v\n", err)
		}
	}
	if site.InMaintenance() && !site.IsLaravel() {
		if err := d.maintenanceNginx(ctx, w, site, site.Maintenance); err != nil {
			fmt.Fprintf(w, "Couldn't restore maintenance mode: %v\n", err)
		}
	}
	if err := d.writeAliasesNginx(ctx, w, site); err != nil {
		fmt.Fprintf(w, "Couldn't restore the site's other domains: %v\n", err)
	}
	if site.Protect != nil {
		if err := d.ApplyProtect(ctx, w, site); err != nil {
			fmt.Fprintf(w, "Couldn't restore password protection: %v\n", err)
		}
	}
	if err := d.timingLog(ctx, w, site); err != nil {
		fmt.Fprintf(w, "Couldn't restore response-time logging: %v\n", err)
	}
}

// cacheAssets adds the long-caching block for /build/ to a Laravel site's
// Nginx config, or brings it up to date.
func (d *Deployer) cacheAssets(ctx context.Context, w io.Writer, site store.Site) error {
	if !site.IsLaravel() {
		return nil
	}
	return d.setNginxBlock(ctx, w, NginxConfigPath(site.Domain), assetsBegin, assetsEnd, assetsBlock, "caching for /build/")
}

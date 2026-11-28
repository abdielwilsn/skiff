package laravel

import (
	"context"
	"io"
	"os"

	"skiff/internal/executor"
)

// Nginx answers a request for a name it has no server block for with the
// first block listening on that port. Provisioning removes Ubuntu's default
// site, so that was whichever Skiff config came first: often the panel, the
// only block on port 443 until sites get certificates. A site's domain opened
// over HTTPS before the site had a certificate showed the panel's login page.
//
// The catch-all is the default server for ports 80 and 443 and answers
// nothing: unknown names get no response over HTTP, and their TLS handshake
// is refused (Nginx 1.19.4 and later), or completed with a throwaway
// self-signed certificate on older Nginx, then closed. Its file name doesn't
// start with "skiff-", so it can't collide with a site's config.

const (
	CatchAllNginxPath = "/etc/nginx/sites-available/00-skiff-catch-all"
	catchAllEnabled   = "/etc/nginx/sites-enabled/00-skiff-catch-all"
	catchAllCertDir   = "/etc/nginx/skiff-catch-all"
)

// catchAllScript writes the catch-all, enables it and reloads Nginx. If Nginx
// rejects the config (another block already claims default_server, say),
// the catch-all is removed again so Nginx keeps working as before.
const catchAllScript = `if ! command -v nginx >/dev/null 2>&1 || [ ! -d /etc/nginx/sites-enabled ]; then
    echo "Nginx isn't installed yet; skipping."
    exit 0
fi
CONF=` + CatchAllNginxPath + `
LINK=` + catchAllEnabled + `
CERTS=` + catchAllCertDir + `
# ssl_reject_handshake arrived in Nginx 1.19.4 (Ubuntu 22.04 has 1.18).
NV="$(nginx -v 2>&1 | sed -n 's|.*nginx/\([0-9][0-9.]*\).*|\1|p')"
if [ -n "$NV" ] && [ "$(printf '%s\n1.19.4\n' "$NV" | sort -V | head -n1)" = "1.19.4" ]; then
    TLS="    ssl_reject_handshake on;"
else
    if [ ! -s "$CERTS/cert.pem" ] || [ ! -s "$CERTS/key.pem" ]; then
        mkdir -p "$CERTS"
        chmod 700 "$CERTS"
        openssl req -x509 -nodes -newkey rsa:2048 -days 3650 -subj "/CN=invalid" \
            -keyout "$CERTS/key.pem" -out "$CERTS/cert.pem" 2>/dev/null
        chmod 600 "$CERTS/key.pem"
    fi
    TLS="    ssl_certificate $CERTS/cert.pem;
    ssl_certificate_key $CERTS/key.pem;"
fi
cat > "$CONF" <<EOF
# Managed by Skiff: answers requests for domains this server doesn't host,
# so they never reach a site or the panel by accident.
server {
    listen 80 default_server;
    listen [::]:80 default_server;
    listen 443 ssl default_server;
    listen [::]:443 ssl default_server;
    server_name _;
$TLS
    return 444;
}
EOF
ln -sfn "$CONF" "$LINK"
if ! OUT="$(nginx -t 2>&1)"; then
    echo "$OUT" >&2
    rm -f "$LINK"
    echo "Nginx didn't accept the catch-all; left Nginx as it was." >&2
    exit 1
fi
service nginx reload
echo "Unknown domains now get no answer from this server."`

// EnsureCatchAll installs the catch-all server (see above).
func (d *Deployer) EnsureCatchAll(ctx context.Context, w io.Writer) error {
	step(w, "Turning away requests for domains this server doesn't host")
	return d.run(ctx, w, catchAllScript, executor.Options{})
}

// NeedsCatchAll reports whether Nginx is set up on this machine but the
// catch-all isn't.
func NeedsCatchAll() bool {
	if _, err := os.Stat("/etc/nginx/sites-enabled"); err != nil {
		return false
	}
	_, err := os.Lstat(catchAllEnabled)
	return os.IsNotExist(err)
}

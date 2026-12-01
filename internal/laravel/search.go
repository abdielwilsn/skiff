package laravel

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"regexp"
	"strings"

	"skiff/internal/executor"
	"skiff/internal/store"
)

// Search engines, installed on demand and listening on localhost only:
//
//   - Meilisearch: the official binary in /usr/local/bin, run as the
//     "meilisearch" user, on 127.0.0.1:7700, data in /var/lib/meilisearch.
//   - Typesense: the official .deb, on 127.0.0.1:8108.
//
// Each site that uses one gets its own API key that can only reach indexes
// (collections) starting with the site's prefix, so sites, and a site's
// staging environment, can't read or change each other's data. Laravel Scout
// is pointed at it (SCOUT_DRIVER, SCOUT_PREFIX and the engine's settings);
// other apps get the address, key and SEARCH_INDEX_PREFIX.

const (
	MeilisearchPort = 7700
	TypesensePort   = 8108
)

var searchKeyRe = regexp.MustCompile(`^[A-Za-z0-9]{16,128}$`)

// SearchPrefix is the index prefix a site's key is limited to, e.g.
// "app_example_com_".
func SearchPrefix(domain string) string { return DBNameFor(domain) + "_" }

// SearchLabel is a search engine's display name.
func SearchLabel(engine string) string {
	switch engine {
	case store.SearchMeilisearch:
		return "Meilisearch"
	case store.SearchTypesense:
		return "Typesense"
	}
	return engine
}

const installMeilisearch = `ARCH="$(uname -m)"
case "$ARCH" in
    x86_64|amd64) A=amd64 ;;
    aarch64|arm64) A=aarch64 ;;
    *) echo "Meilisearch has no build for $ARCH." >&2; exit 1 ;;
esac
BIN=/usr/local/bin/meilisearch
if [ ! -x "$BIN" ]; then
    echo "==> Downloading Meilisearch"
    TMP="$(mktemp "$BIN.XXXXXX")"
    trap 'rm -f "$TMP"' EXIT
    curl -fsSL --retry 3 -o "$TMP" "https://github.com/meilisearch/meilisearch/releases/latest/download/meilisearch-linux-$A"
    chmod 755 "$TMP"
    "$TMP" --version
    mv -f "$TMP" "$BIN"
fi
"$BIN" --version
id -u meilisearch >/dev/null 2>&1 || useradd --system --home-dir /var/lib/meilisearch --shell /usr/sbin/nologin meilisearch
install -d -o meilisearch -g meilisearch -m 750 /var/lib/meilisearch /var/lib/meilisearch/data /var/lib/meilisearch/dumps /var/lib/meilisearch/snapshots
# Indexing may use up to a quarter of the RAM (Meilisearch's default is
# two thirds), leaving room for PHP and the databases.
MEM_MB=$(awk '/MemTotal/ {print int($2/1024)}' /proc/meminfo)
INDEX_MB=$(( MEM_MB / 4 )); [ "$INDEX_MB" -ge 128 ] || INDEX_MB=128
install -d -m 755 /etc/skiff
umask 077
cat > /etc/skiff/meilisearch.env <<EOF
# Managed by Skiff
MEILI_ENV=production
MEILI_MASTER_KEY=$SKIFF_SEARCH_KEY
MEILI_HTTP_ADDR=127.0.0.1:7700
MEILI_DB_PATH=/var/lib/meilisearch/data
MEILI_DUMP_DIR=/var/lib/meilisearch/dumps
MEILI_SNAPSHOT_DIR=/var/lib/meilisearch/snapshots
MEILI_NO_ANALYTICS=true
MEILI_MAX_INDEXING_MEMORY=${INDEX_MB}Mb
EOF
umask 022
cat > /etc/systemd/system/meilisearch.service <<'EOF'
# Managed by Skiff
[Unit]
Description=Meilisearch
After=network.target

[Service]
Type=simple
User=meilisearch
Group=meilisearch
WorkingDirectory=/var/lib/meilisearch
EnvironmentFile=/etc/skiff/meilisearch.env
ExecStart=/usr/local/bin/meilisearch
Restart=on-failure
RestartSec=3
LimitNOFILE=65535

[Install]
WantedBy=multi-user.target
EOF
systemctl daemon-reload
systemctl enable meilisearch >/dev/null 2>&1
systemctl restart meilisearch
for i in $(seq 1 60); do
    if curl -fsS http://127.0.0.1:7700/health 2>/dev/null | grep -q available; then
        echo "Meilisearch is running on 127.0.0.1:7700 (indexing memory: ${INDEX_MB} MB)"
        exit 0
    fi
    sleep 1
done
echo "Meilisearch didn't start. Last log lines:" >&2
journalctl -u meilisearch -n 30 --no-pager -o cat >&2 || true
exit 1`

const installTypesense = pkgsInstalledFn + `export DEBIAN_FRONTEND=noninteractive
case "$(uname -m)" in
    x86_64|amd64) A=amd64 ;;
    aarch64|arm64) A=arm64 ;;
    *) echo "Typesense has no build for $(uname -m)." >&2; exit 1 ;;
esac
if ! pkgs_installed typesense-server; then
    V="$(curl -fsSL https://api.github.com/repos/typesense/typesense/releases/latest 2>/dev/null | sed -n 's/.*"tag_name": *"v\{0,1\}\([0-9][0-9.]*\)".*/\1/p' | head -n1)"
    [ -n "$V" ] || V=29.0
    echo "==> Downloading Typesense $V"
    TMP="$(mktemp -d)"
    trap 'rm -rf "$TMP"' EXIT
    curl -fsSL --retry 3 -o "$TMP/typesense.deb" "https://dl.typesense.org/releases/$V/typesense-server-$V-$A.deb"
    apt_install "$TMP/typesense.deb"
fi
install -d -m 755 /etc/typesense
umask 077
cat > /etc/typesense/typesense-server.ini <<EOF
; Managed by Skiff: localhost only.
[server]
api-address = 127.0.0.1
api-port = 8108
data-dir = /var/lib/typesense
api-key = $SKIFF_SEARCH_KEY
log-dir = /var/log/typesense
EOF
umask 022
install -d /var/lib/typesense /var/log/typesense
systemctl enable typesense-server >/dev/null 2>&1
systemctl restart typesense-server
for i in $(seq 1 60); do
    if curl -fsS http://127.0.0.1:8108/health 2>/dev/null | grep -q '"ok": *true'; then
        echo "Typesense $(dpkg-query -W -f='${Version}' typesense-server) is running on 127.0.0.1:8108"
        exit 0
    fi
    sleep 1
done
echo "Typesense didn't start. Last log lines:" >&2
journalctl -u typesense-server -n 30 --no-pager -o cat >&2 || true
exit 1`

// InstallSearch installs Meilisearch or Typesense with the given admin key.
// Safe to re-run; a new key replaces the old one (sites' keys then need
// creating again).
func (d *Deployer) InstallSearch(ctx context.Context, w io.Writer, engine, adminKey string) error {
	if !searchKeyRe.MatchString(adminKey) {
		return fmt.Errorf("invalid search admin key")
	}
	var script string
	switch engine {
	case store.SearchMeilisearch:
		script = installMeilisearch
	case store.SearchTypesense:
		script = installTypesense
	default:
		return fmt.Errorf("unknown search engine %q", engine)
	}
	step(w, "Installing %s", SearchLabel(engine))
	return d.run(ctx, w, script, executor.Options{Env: []string{"SKIFF_SEARCH_KEY=" + adminKey}})
}

// meiliKeyUID is the fixed id of a site's Meilisearch key, so using it
// again finds the same key instead of piling up new ones.
func meiliKeyUID(domain string) string {
	h := sha256.Sum256([]byte("skiff-search:" + domain))
	h[6] = h[6]&0x0f | 0x40 // version 4
	h[8] = h[8]&0x3f | 0x80 // variant
	x := hex.EncodeToString(h[:16])
	return x[0:8] + "-" + x[8:12] + "-" + x[12:16] + "-" + x[16:20] + "-" + x[20:32]
}

// typesenseSiteKey is a site's Typesense key, derived from the admin key so
// it's the same every time.
func typesenseSiteKey(adminKey, domain string) string {
	m := hmac.New(sha256.New, []byte(adminKey))
	m.Write([]byte("skiff-search:" + domain))
	return hex.EncodeToString(m.Sum(nil))[:40]
}

// siteSearchKey creates (or finds) the site's own key, limited to its
// prefix, and returns it.
func (d *Deployer) siteSearchKey(ctx context.Context, w io.Writer, site store.Site, engine, adminKey string) (string, error) {
	prefix := SearchPrefix(site.Domain)
	var script string
	switch engine {
	case store.SearchMeilisearch:
		uid := meiliKeyUID(site.Domain)
		script = fmt.Sprintf(`H="Authorization: Bearer $SKIFF_SEARCH_KEY"
U=http://127.0.0.1:7700
curl -sS -o /dev/null -X POST "$U/keys" -H "$H" -H 'Content-Type: application/json' \
    --data '{"uid":"%[1]s","name":"skiff %[2]s","description":"Created by Skiff for %[2]s","actions":["*"],"indexes":["%[3]s*"],"expiresAt":null}' 2>/dev/null || true
curl -fsS "$U/keys/%[1]s" -H "$H" | grep -o '"key":"[A-Za-z0-9]*"' | head -n1 | cut -d'"' -f4`, uid, site.Domain, prefix)
	case store.SearchTypesense:
		key := typesenseSiteKey(adminKey, site.Domain)
		script = fmt.Sprintf(`U=http://127.0.0.1:8108
code="$(curl -sS -o /dev/null -w '%%{http_code}' -X POST "$U/keys" -H "X-TYPESENSE-API-KEY: $SKIFF_SEARCH_KEY" -H 'Content-Type: application/json' \
    --data '{"value":"%[1]s","description":"Created by Skiff for %[2]s","actions":["*"],"collections":["%[3]s.*"]}')"
case "$code" in 201|409) echo %[1]s ;; *) echo "Typesense refused the new key (HTTP $code)." >&2; exit 1 ;; esac`, key, site.Domain, prefix)
	default:
		return "", fmt.Errorf("unknown search engine %q", engine)
	}
	var out bytes.Buffer
	if err := d.run(ctx, &out, script, executor.Options{Env: []string{"SKIFF_SEARCH_KEY=" + adminKey}}); err != nil {
		return "", fmt.Errorf("create %s's key for %s: %v", SearchLabel(engine), site.Domain, strings.TrimSpace(out.String()))
	}
	key := strings.TrimSpace(out.String())
	if !searchKeyRe.MatchString(key) {
		return "", fmt.Errorf("%s didn't return a key for %s; is it running?", SearchLabel(engine), site.Domain)
	}
	fmt.Fprintf(w, "Created %s's own key for %s, limited to indexes starting with %s\n", site.Domain, SearchLabel(engine), prefix)
	return key, nil
}

// UseSearch gives the site its own key and points its .env at the engine.
func (d *Deployer) UseSearch(ctx context.Context, w io.Writer, site store.Site, engine, adminKey string) error {
	if !searchKeyRe.MatchString(adminKey) {
		return fmt.Errorf("%s isn't installed", SearchLabel(engine))
	}
	step(w, "Connecting %s to %s", site.Domain, SearchLabel(engine))
	key, err := d.siteSearchKey(ctx, w, site, engine, adminKey)
	if err != nil {
		return err
	}
	prefix := SearchPrefix(site.Domain)
	var keys string
	switch engine {
	case store.SearchMeilisearch:
		keys = fmt.Sprintf(`set_env MEILISEARCH_HOST http://127.0.0.1:%d
set_env MEILISEARCH_KEY "$SKIFF_SITE_KEY"
echo "MEILISEARCH_HOST=http://127.0.0.1:%[1]d, MEILISEARCH_KEY=(the site's own key)"
`, MeilisearchPort)
	case store.SearchTypesense:
		keys = fmt.Sprintf(`set_env TYPESENSE_HOST 127.0.0.1
set_env TYPESENSE_PORT %d
set_env TYPESENSE_PROTOCOL http
set_env TYPESENSE_API_KEY "$SKIFF_SITE_KEY"
echo "TYPESENSE_HOST=127.0.0.1, TYPESENSE_PORT=%[1]d, TYPESENSE_API_KEY=(the site's own key)"
`, TypesensePort)
	}
	if site.IsLaravel() {
		keys += fmt.Sprintf(`set_env SCOUT_DRIVER %[1]s
set_env SCOUT_PREFIX %[2]s
echo "SCOUT_DRIVER=%[1]s, SCOUT_PREFIX=%[2]s"
`, engine, prefix)
	} else {
		keys += fmt.Sprintf(`set_env SEARCH_INDEX_PREFIX %[1]s
echo "SEARCH_INDEX_PREFIX=%[1]s (the key only works for indexes starting with it)"
`, prefix)
	}
	script := locate(site.Domain) + setEnvFn + keys + configCache
	opt := executor.Options{User: SiteUser, Env: []string{"SKIFF_SITE_KEY=" + key}}
	if err := d.run(ctx, w, withPHP(site.PHPVersion, script), opt); err != nil {
		return fmt.Errorf("update .env: %w", err)
	}
	if site.IsLaravel() {
		fmt.Fprintf(w, "\nYour app needs Laravel Scout and the %s client: composer require laravel/scout %s\n", SearchLabel(engine),
			map[string]string{store.SearchMeilisearch: "meilisearch/meilisearch-php http-interop/http-factory-guzzle", store.SearchTypesense: "typesense/typesense-php"}[engine])
	}
	return nil
}

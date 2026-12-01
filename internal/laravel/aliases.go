package laravel

import (
	"context"
	"fmt"
	"io"
	"strings"

	"skiff/internal/executor"
	"skiff/internal/shell"
	"skiff/internal/store"
)

// Domain aliases: other domains of a site. An alias either serves the site
// as it is (krave.ng next to app.krave.ng) or redirects to the site's domain
// with a 301 (www.example.com to example.com).
//
//   - Served aliases are added to server_name in the site's own server block
//     (the one with its locations: the HTTPS block once there's a
//     certificate), so they get exactly the same configuration.
//   - Redirects, and the plain-HTTP side of served aliases on an HTTPS site,
//     live in a file of their own that Skiff rewrites whenever the aliases
//     change: AliasesConfigPath.
//   - With HTTPS, the site's certificate covers every alias too (one
//     certificate, named after the site's domain).

// MaxAliases bounds a site's aliases.
const MaxAliases = 20

// AliasesConfigPath is the Nginx config Skiff writes for a site's aliases.
func AliasesConfigPath(domain string) string { return NginxConfigPath(domain) + ".aliases" }
func aliasesEnabledPath(domain string) string {
	return nginxEnabledPath(domain) + ".aliases"
}

// AliasesConfig is the content of AliasesConfigPath, or "" when nothing
// needs it.
func AliasesConfig(site store.Site) string {
	served, redirects := site.ServedAliases(), site.RedirectAliases()
	if len(redirects) == 0 && (len(served) == 0 || !site.HTTPS) {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "# Managed by Skiff: the other domains of %s. Rewritten whenever they change.\n", site.Domain)
	block := func(listen []string, names []string, extra, target string) {
		b.WriteString("server {\n")
		for _, l := range listen {
			fmt.Fprintf(&b, "    listen %s;\n", l)
		}
		fmt.Fprintf(&b, "    server_name %s;\n", strings.Join(names, " "))
		b.WriteString(extra)
		fmt.Fprintf(&b, "    location / {\n        return 301 %s$request_uri;\n    }\n}\n", target)
	}
	http := []string{"80", "[::]:80"}
	if site.HTTPS {
		if len(served) > 0 {
			block(http, served, "", "https://$host")
		}
		if len(redirects) > 0 {
			block(http, redirects, "", "https://"+site.Domain)
			live := "/etc/letsencrypt/live/" + site.Domain
			tls := fmt.Sprintf(`    ssl_certificate %[1]s/fullchain.pem;
    ssl_certificate_key %[1]s/privkey.pem;
    include /etc/letsencrypt/options-ssl-nginx.conf;
    ssl_dhparam /etc/letsencrypt/ssl-dhparams.pem;
`, live)
			block([]string{"443 ssl", "[::]:443 ssl"}, redirects, tls, "https://"+site.Domain)
		}
	} else if len(redirects) > 0 {
		block(http, redirects, "", "http://"+site.Domain)
	}
	return b.String()
}

// servedNamesScript sets server_name in the site's main server block (the
// one with locations) of $CONF to the site's domain plus $NAMES. Other server
// blocks, such as certbot's HTTP-to-HTTPS redirect, are left alone.
const servedNamesScript = `awk -v primary="$PRIMARY" -v names="$NAMES" '
function flush(   i, main) {
    main = 0
    for (i = 1; i <= n; i++) if (buf[i] ~ /^[[:space:]]*location[[:space:]]/) main = 1
    for (i = 1; i <= n; i++) {
        line = buf[i]
        if (main && line ~ /^[[:space:]]*server_name[[:space:]]/) {
            split(line, f, /[[:space:];]+/)
            first = (f[1] == "") ? f[3] : f[2]
            if (first == primary) {
                match(line, /^[[:space:]]*/)
                line = substr(line, 1, RLENGTH) "server_name " primary (names == "" ? "" : " " names) ";"
            }
        }
        print line
    }
    n = 0
}
{
    if (!inblock && $0 ~ /^[[:space:]]*server[[:space:]]*\{/) { inblock = 1; depth = 0 }
    if (inblock) {
        buf[++n] = $0
        code = $0
        sub(/#.*/, "", code)
        depth += gsub(/\{/, "{", code) - gsub(/\}/, "}", code)
        if (depth <= 0) { inblock = 0; flush() }
        next
    }
    print
}
END { if (n) flush() }
' "$CONF"`

// ApplyAliases brings Nginx (and, with HTTPS, the certificate) in line with
// the site's aliases. If Nginx rejects the result, its configs are put back
// as they were. If the certificate can't cover a new alias (its DNS doesn't
// point here yet, say), an error is returned and the caller undoes the
// change: an alias without a certificate would show browsers a warning.
func (d *Deployer) ApplyAliases(ctx context.Context, w io.Writer, site store.Site, email string) error {
	if err := checkDomainPath(site.Domain); err != nil {
		return err
	}
	for _, a := range site.Aliases {
		if err := checkDomainPath(a.Domain); err != nil {
			return err
		}
	}
	step(w, "Domains: %s", strings.Join(site.AllDomains(), ", "))
	if err := d.writeAliasesNginx(ctx, w, site); err != nil {
		return err
	}
	if !site.HTTPS {
		return nil
	}
	return d.expandCert(ctx, w, site, email)
}

// writeAliasesNginx sets the served names and writes (or removes) the
// aliases' own config, with a rollback if Nginx rejects them.
func (d *Deployer) writeAliasesNginx(ctx context.Context, w io.Writer, site store.Site) error {
	q := shell.Quote
	script := fmt.Sprintf(`CONF=%[1]s
ALIASES=%[2]s
ENABLED=%[3]s
PRIMARY=%[4]s
NAMES=%[5]s
export SKIFF_ALIASES="$(cat)"
[ -f "$CONF" ] || { echo "No Nginx config yet; the aliases are added on the first deploy."; exit 0; }
BAK="$(mktemp)"; ABAK="$(mktemp)"; TMP="$(mktemp)"
trap 'rm -f "$BAK" "$ABAK" "$TMP"' EXIT
cp "$CONF" "$BAK"
HAD_ALIASES=no
if [ -f "$ALIASES" ]; then cp "$ALIASES" "$ABAK"; HAD_ALIASES=yes; fi
`+servedNamesScript+` > "$TMP"
cmp -s "$TMP" "$CONF" || cat "$TMP" > "$CONF"
if [ -n "$SKIFF_ALIASES" ]; then
    printf '%%s\n' "$SKIFF_ALIASES" > "$ALIASES"
    ln -sfn "$ALIASES" "$ENABLED"
else
    rm -f "$ENABLED" "$ALIASES"
fi
if ! nginx -t; then
    cat "$BAK" > "$CONF"
    if [ "$HAD_ALIASES" = yes ]; then cat "$ABAK" > "$ALIASES"; ln -sfn "$ALIASES" "$ENABLED"; else rm -f "$ENABLED" "$ALIASES"; fi
    echo "Nginx rejected the change; put the site's config back as it was." >&2
    exit 1
fi
service nginx reload
served="$(grep -m1 -E "^[[:space:]]*server_name[[:space:]]+$(printf '%%s' "$PRIMARY" | sed 's/[.]/[.]/g')([[:space:];]|$)" "$CONF" | sed -E 's/^[[:space:]]*server_name[[:space:]]+//; s/;.*//')"
echo "Serving: ${served:-$PRIMARY}"
[ -z "$SKIFF_ALIASES" ] || echo "Redirects and HTTP for the other domains: $ALIASES"`,
		q(NginxConfigPath(site.Domain)), q(AliasesConfigPath(site.Domain)), q(aliasesEnabledPath(site.Domain)),
		q(site.Domain), q(strings.Join(site.ServedAliases(), " ")))
	return d.run(ctx, w, script, executor.Options{Stdin: strings.NewReader(AliasesConfig(site))})
}

// expandCert makes the site's certificate cover exactly its domain and
// aliases (adding or dropping names), without touching Nginx's config.
func (d *Deployer) expandCert(ctx context.Context, w io.Writer, site store.Site, email string) error {
	if err := d.ensureCertbot(ctx, w); err != nil {
		return err
	}
	step(w, "Certificate for %s", strings.Join(site.AllDomains(), ", "))
	args := []string{"certonly", "--nginx", "--non-interactive", "--agree-tos", "--keep-until-expiring", "--cert-name", site.Domain}
	for _, dom := range site.AllDomains() {
		args = append(args, "-d", dom)
	}
	if email != "" {
		args = append(args, "--email", email)
	} else {
		args = append(args, "--register-unsafely-without-email")
	}
	if d.ACMEServer != "" {
		args = append(args, "--server", d.ACMEServer)
	}
	if d.ACMEInsecure {
		args = append(args, "--no-verify-ssl")
	}
	for i, a := range args {
		args[i] = shell.Quote(a)
	}
	env := ""
	if d.ACMEInsecure {
		env = "PYTHONWARNINGS=ignore "
	}
	script := env + "certbot " + strings.Join(args, " ") + "\nnginx -t\nservice nginx reload"
	if err := d.run(ctx, w, script, executor.Options{}); err != nil {
		fmt.Fprint(w, `
Let's Encrypt couldn't verify every domain. Each one's DNS must point at this
server (and port 80 be open) before it can be added to an HTTPS site.
`)
		return fmt.Errorf("certbot: %w", err)
	}
	return nil
}

// removeAliasesNginx deletes a domain's aliases config (site deleted, or
// moved to another domain).
func removeAliasesNginx(domain string) string {
	return fmt.Sprintf("rm -f %s %s", shell.Quote(aliasesEnabledPath(domain)), shell.Quote(AliasesConfigPath(domain)))
}

// ServedNames lists the names in server_name of the site's main server
// block, as Nginx serves it now (it may have been edited by hand).
func (d *Deployer) ServedNames(ctx context.Context, site store.Site) ([]string, error) {
	script := fmt.Sprintf(`CONF=%s
[ -f "$CONF" ] || exit 0
awk '
function flush(   i, main, f, k) {
    main = 0
    for (i = 1; i <= n; i++) if (buf[i] ~ /^[[:space:]]*location[[:space:]]/) main = 1
    if (main) for (i = 1; i <= n; i++) if (buf[i] ~ /^[[:space:]]*server_name[[:space:]]/) {
        line = buf[i]; sub(/^[[:space:]]*server_name[[:space:]]+/, "", line); sub(/;.*/, "", line)
        print line
    }
    n = 0
}
{
    if (!inblock && $0 ~ /^[[:space:]]*server[[:space:]]*\{/) { inblock = 1; depth = 0 }
    if (inblock) {
        buf[++n] = $0; code = $0; sub(/#.*/, "", code)
        depth += gsub(/\{/, "{", code) - gsub(/\}/, "}", code)
        if (depth <= 0) { inblock = 0; flush() }
    }
}
END { if (n) flush() }
' "$CONF"`, shell.Quote(NginxConfigPath(site.Domain)))
	var out strings.Builder
	if err := d.Exec.Run(ctx, script, executor.Options{}, &out); err != nil {
		return nil, err
	}
	var names []string
	seen := map[string]bool{}
	for _, f := range strings.Fields(out.String()) {
		if !seen[f] {
			seen[f] = true
			names = append(names, f)
		}
	}
	return names, nil
}

// CertNames lists the domains the site's certificate covers.
func (d *Deployer) CertNames(ctx context.Context, site store.Site) ([]string, error) {
	var out strings.Builder
	err := d.Exec.Run(ctx, "openssl x509 -noout -ext subjectAltName -in "+shell.Quote(certPath(site.Domain)), executor.Options{}, &out)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, f := range strings.FieldsFunc(out.String(), func(r rune) bool { return r == ',' || r == ' ' || r == '\n' }) {
		if n, ok := strings.CutPrefix(f, "DNS:"); ok {
			names = append(names, n)
		}
	}
	return names, nil
}

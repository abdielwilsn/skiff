package laravel

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"strings"
	"time"

	"skiff/internal/executor"
	"skiff/internal/shell"
	"skiff/internal/store"
)

// HTTPS uses Let's Encrypt through certbot's Nginx plugin. certbot edits the
// site's existing server block in place (so user edits survive), adds an
// HTTP->HTTPS redirect, and Ubuntu's certbot package renews certificates
// automatically with a systemd timer.

func certPath(domain string) string { return "/etc/letsencrypt/live/" + domain + "/cert.pem" }

// reservedSuffixes can never get a publicly trusted certificate.
var reservedSuffixes = []string{".test", ".local", ".localhost", ".internal", ".invalid", ".example", ".lan", ".home.arpa"}

// HTTPSEligible reports whether Let's Encrypt can issue for domain, and why not.
func HTTPSEligible(domain string) (bool, string) {
	if net.ParseIP(domain) != nil {
		return false, "Let's Encrypt can't issue certificates for IP addresses. Use a domain name pointed at this server."
	}
	if domain == "localhost" || !strings.Contains(domain, ".") {
		return false, "HTTPS needs a public domain name (like app.example.com) pointed at this server."
	}
	for _, s := range reservedSuffixes {
		if strings.HasSuffix(domain, s) {
			return false, "Domains ending in " + s + " aren't public, so Let's Encrypt can't issue for them."
		}
	}
	return true, ""
}

func (d *Deployer) certbotFlags(domain, email string) string {
	args := []string{
		"--nginx", "--non-interactive", "--agree-tos",
		"--cert-name", domain, "-d", domain,
		"--redirect", "--keep-until-expiring",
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
	return strings.Join(args, " ")
}

const installCertbot = pkgsInstalledFn + `
if ! pkgs_installed certbot python3-certbot-nginx; then
    echo "Installing certbot (first time only)"
    export DEBIAN_FRONTEND=noninteractive
    dpkg --configure -a || true   # finish any interrupted install first
    apt_update
    apt_install certbot python3-certbot-nginx
fi
certbot --version`

// pkgsInstalledFn defines a bash function that succeeds only when every named
// package is fully installed. ("dpkg -s" also succeeds for half-configured
// packages, which would make a failed install look done and never be retried.)
const pkgsInstalledFn = `pkgs_installed() {
    for p in "$@"; do
        dpkg-query -W -f='${Status}' "$p" 2>/dev/null | grep -q "install ok installed" || return 1
    done
}
` + aptRetries

// aptRetries makes apt retry downloads that fail with a temporary error (a
// busy mirror or PPA returning 503) instead of failing the whole install.
// apt_install also retries the whole install a few times: packages that
// already downloaded are cached, so each pass only fetches what's missing.
const aptRetries = `if [ -d /etc/apt/apt.conf.d ] && [ ! -f /etc/apt/apt.conf.d/80-skiff-retries ]; then
    echo 'Acquire::Retries "5";' > /etc/apt/apt.conf.d/80-skiff-retries
fi
# apt_update refreshes package lists. It accepts a repository changing its
# Label, as ppa:ondrej/php did when it was marked deprecated: apt otherwise
# refuses to update until someone confirms it by hand. A changed origin,
# suite or codename still stops it.
#
# A repository caught mid-sync ("File has unexpected size ... Mirror sync in
# progress?", common on packages.sury.org's CDN) fails the update even though
# nothing is wrong for long, so it's retried. If it still fails, apt keeps the
# lists it already had and the install carries on with those: the package may
# well come from another repository. APT_LISTS_STALE tells later steps why a
# package might be missing.
APT_LISTS_STALE=
apt_update() {
    local i
    for i in 1 2 3; do
        apt-get update -q -o Acquire::AllowReleaseInfoChange::Label=true && { APT_LISTS_STALE=; return 0; }
        echo "A package repository didn't update (it may be mid-sync); retrying in $((i * 20)) seconds ($i/3)"
        sleep $((i * 20))
    done
    if apt-get update -q -o Acquire::AllowReleaseInfoChange::Label=true; then
        APT_LISTS_STALE=
        return 0
    fi
    APT_LISTS_STALE=1
    echo "Warning: some package lists couldn't be refreshed; carrying on with the ones this server already has." >&2
    return 0
}
apt_install() {
    local i
    for i in 1 2 3; do
        apt-get install -y -q "$@" && return 0
        echo "Some packages didn't download (the mirror may be busy); retrying in 20 seconds ($i/3)"
        sleep 20
    done
    apt-get install -y -q "$@"
}
`

// EnableHTTPS obtains a certificate for the site and switches it to HTTPS.
func (d *Deployer) EnableHTTPS(ctx context.Context, w io.Writer, site store.Site, email string) error {
	if ok, why := HTTPSEligible(site.Domain); !ok {
		return fmt.Errorf("%s", why)
	}
	cloudflare, err := d.checkDNS(ctx, w, site.Domain)
	if err != nil {
		return err
	}
	if err := d.ensureCertbot(ctx, w); err != nil {
		return err
	}
	// certbot handles the site's own domain; its other domains are added to
	// the certificate afterwards (ApplyAliases), so certbot never rewrites
	// their server blocks.
	if len(site.Aliases) > 0 {
		plain := site
		plain.Aliases, plain.HTTPS = nil, false
		if err := d.writeAliasesNginx(ctx, w, plain); err != nil {
			return err
		}
	}
	if err := d.issueCert(ctx, w, site.Domain, email, NginxConfigPath(site.Domain)); err != nil {
		if len(site.Aliases) > 0 {
			_ = d.writeAliasesNginx(ctx, w, site)
		}
		return cloudflareCertError(err, cloudflare, site.Domain)
	}
	if len(site.Aliases) > 0 {
		secure := site
		secure.HTTPS = true
		if err := d.ApplyAliases(ctx, w, secure, email); err != nil {
			fmt.Fprintf(w, "\n%s has HTTPS, but the certificate doesn't cover its other domains yet (%v).\nOnce their DNS points here, use \"Renew certificate\" on the site's Domains page.\n", site.Domain, err)
		}
	}
	step(w, "Switching APP_URL to https")
	if err := d.setAppURLScheme(ctx, w, site, "http", "https"); err != nil {
		return err
	}
	if site.Reverb {
		secure := site
		secure.HTTPS = true
		reverbAfterHTTPS(ctx, d, w, secure)
	}
	fmt.Fprintf(w, "\nLive at https://%s (certificates renew automatically)\n", site.Domain)
	if cloudflare {
		fmt.Fprintln(w, "Behind Cloudflare: set its SSL/TLS encryption mode to Full (strict), so Cloudflare checks this certificate.")
	}
	return nil
}

// cloudflareCertError adds the way out to a failed certificate request for
// a domain behind Cloudflare's proxy.
func cloudflareCertError(err error, cloudflare bool, domain string) error {
	if !cloudflare {
		return err
	}
	return fmt.Errorf("%w\n\n%s is behind Cloudflare's proxy, which may have redirected Let's Encrypt's check to HTTPS.\n%s", err, domain, CloudflareCertSteps(domain))
}

// checkDNS fails early, with an explanation, when domain doesn't resolve,
// and reports whether it's behind Cloudflare's proxy.
func (d *Deployer) checkDNS(ctx context.Context, w io.Writer, domain string) (bool, error) {
	step(w, "Checking DNS for %s", domain)
	// getent exits non-zero for unknown names; "|| true" keeps pipefail from
	// aborting before the explanation below is printed.
	dns := fmt.Sprintf(`RESOLVED="$(getent ahosts %[1]s 2>/dev/null | awk '{print $1}' | sort -u | tr '\n' ' ' || true)"
if [ -z "$RESOLVED" ]; then
    echo "%[2]s does not resolve yet. Add a DNS A record pointing at this server, wait for it to propagate, then try again." >&2
    exit 1
fi
echo "%[2]s resolves to: $RESOLVED"
MINE="$(hostname -I 2>/dev/null || true)"
MATCH=no
for ip in $RESOLVED; do
    case " $MINE " in *" $ip "*) MATCH=yes ;; esac
done
if [ "$MATCH" = yes ]; then
    echo "That's this server."
else
    echo "Note: none of those addresses are on this server's interfaces ($MINE)."
    echo "That's expected behind NAT or a load balancer; otherwise the DNS record may point elsewhere."
fi`, shell.Quote(domain), domain)
	if err := d.run(ctx, w, dns, executor.Options{}); err != nil {
		return false, fmt.Errorf("DNS check: %w", err)
	}
	lctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if BehindCloudflare(lctx, domain) {
		cloudflareNote(w, domain)
		return true, nil
	}
	return false, nil
}

func (d *Deployer) ensureCertbot(ctx context.Context, w io.Writer) error {
	step(w, "Preparing certbot")
	if err := d.run(ctx, w, installCertbot, executor.Options{}); err != nil {
		return fmt.Errorf("install certbot: %w", err)
	}
	return nil
}

// issueCert runs certbot against the server block in confPath, which must
// already exist and contain server_name domain.
func (d *Deployer) issueCert(ctx context.Context, w io.Writer, domain, email, confPath string) error {
	step(w, "Requesting a Let's Encrypt certificate")
	env := ""
	if d.ACMEInsecure {
		env = "PYTHONWARNINGS=ignore " // silence per-request TLS warnings from test CAs
	}
	issue := fmt.Sprintf(`test -f %[1]s || { echo "Missing Nginx config %[1]s; deploy the site first." >&2; exit 1; }
%[3]scertbot %[2]s
nginx -t
service nginx reload`, shell.Quote(confPath), d.certbotFlags(domain, email), env)
	if err := d.run(ctx, w, issue, executor.Options{}); err != nil {
		fmt.Fprint(w, `
Let's Encrypt could not verify the domain. Common causes:
  - DNS doesn't point at this server yet (it can take a while to propagate)
  - port 80 is blocked by a firewall (ufw, or your provider's cloud firewall)
  - too many recent attempts for this domain (Let's Encrypt rate limits)
`)
		return fmt.Errorf("certbot: %w", err)
	}
	return nil
}

// DisableHTTPS removes the certificate and resets the site's Nginx config to
// Skiff's plain-HTTP template.
func (d *Deployer) DisableHTTPS(ctx context.Context, w io.Writer, site store.Site) error {
	q := shell.Quote
	step(w, "Restoring the plain HTTP Nginx config")
	ng := fmt.Sprintf(`cat > %[1]s
ln -sfn %[1]s %[2]s
nginx -t
service nginx reload`, q(NginxConfigPath(site.Domain)), q(nginxEnabledPath(site.Domain)))
	if err := d.run(ctx, w, ng, executor.Options{Stdin: strings.NewReader(NginxConfig(site))}); err != nil {
		return fmt.Errorf("restore nginx config: %w", err)
	}
	plain := site
	plain.HTTPS = false
	d.restoreNginxExtras(ctx, w, plain)

	step(w, "Deleting the certificate")
	if err := d.run(ctx, w, d.deleteCertScript(site.Domain), executor.Options{}); err != nil {
		return err
	}

	step(w, "Switching APP_URL to http")
	if err := d.setAppURLScheme(ctx, w, site, "https", "http"); err != nil {
		return err
	}
	if site.Reverb {
		site.HTTPS = false
		reverbAfterHTTPS(ctx, d, w, site)
	}
	return nil
}

// reverbAfterHTTPS moves Reverb to the site's new scheme (wss:// or ws://).
// A failure is reported, not returned: HTTPS itself changed fine.
func reverbAfterHTTPS(ctx context.Context, d *Deployer, w io.Writer, site store.Site) {
	rebuild, err := d.RefreshReverb(ctx, w, site)
	switch {
	case err != nil:
		fmt.Fprintf(w, "\nReverb couldn't follow the change: %v\nTurn Reverb off and on again on the site's Overview.\n", err)
	case rebuild:
		fmt.Fprintf(w, "\nDeploy the site again so its front end connects to Reverb with %s.\n", map[bool]string{true: "wss://", false: "ws://"}[site.HTTPS])
	}
}

func (d *Deployer) deleteCertScript(domain string) string {
	return fmt.Sprintf(`if command -v certbot >/dev/null 2>&1 && [ -d /etc/letsencrypt/live/%[1]s ]; then
    certbot delete --non-interactive --cert-name %[1]s
else
    echo "No certificate to delete."
fi`, shell.Quote(domain))
}

// setAppURLScheme rewrites APP_URL only if it is exactly from://domain, so a
// custom APP_URL is left alone.
func (d *Deployer) setAppURLScheme(ctx context.Context, w io.Writer, site store.Site, from, to string) error {
	script := locate(site.Domain) + fmt.Sprintf(`[ -d "$SITE" ] || { echo "Site directory missing; skipping."; exit 0; }
if [ -f "$ENVF" ] && grep -q '^APP_URL=%[1]s://%[3]s/\?$' "$ENVF"; then
    sed -i 's|^APP_URL=%[1]s://%[3]s/\?$|APP_URL=%[2]s://%[4]s|' "$ENVF"
    echo "APP_URL=%[2]s://%[4]s"
    if [ -f "$APP/bootstrap/cache/config.php" ]; then cd "$APP" && php artisan config:cache; fi
else
    echo "APP_URL is customised or missing; left unchanged."
fi`, from, to, strings.ReplaceAll(site.Domain, ".", `\.`), site.Domain)
	return d.run(ctx, w, withPHP(site.PHPVersion, script), executor.Options{User: SiteUser})
}

// CertExpiry reads when the site's certificate expires.
func (d *Deployer) CertExpiry(ctx context.Context, site store.Site) (time.Time, error) {
	var out bytes.Buffer
	err := d.Exec.Run(ctx, "openssl x509 -enddate -noout -in "+shell.Quote(certPath(site.Domain)), executor.Options{}, &out)
	if err != nil {
		return time.Time{}, err
	}
	v := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(out.String()), "notAfter="))
	return time.Parse("Jan _2 15:04:05 2006 MST", v)
}

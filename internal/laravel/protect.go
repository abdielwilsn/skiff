package laravel

import (
	"context"
	"fmt"
	"io"
	"net"
	"regexp"
	"strings"

	"skiff/internal/executor"
	"skiff/internal/shell"
	"skiff/internal/store"
)

// Password protection: Nginx asks for a username and password (HTTP basic
// auth) before serving any page, for staging environments and previews that
// shouldn't be public. Listed addresses (an office, a VPN) skip the
// password. Let's Encrypt's checks always get through, so HTTPS keeps
// renewing.
//
//   - /etc/nginx/skiff-auth/<domain>: the user and bcrypt hash (root:www-data, 640)
//   - /etc/nginx/conf.d/skiff-allow-<domain>.conf: the addresses that skip it
//   - a marked block in the site's server config

const (
	protectBegin = "# skiff:protect begin (managed by Skiff)"
	protectEnd   = "# skiff:protect end"
	authDir      = "/etc/nginx/skiff-auth"
)

var protectUserRe = regexp.MustCompile(`^[A-Za-z0-9._@-]{1,64}$`)

// ValidProtectUser accepts simple usernames.
func ValidProtectUser(u string) bool { return protectUserRe.MatchString(u) }

// ParseAllowIPs reads addresses and ranges (1.2.3.4, 10.0.0.0/8, 2001:db8::/32).
func ParseAllowIPs(s string) ([]string, error) {
	var out []string
	for _, f := range strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ' ' || r == '\n' || r == '\r' || r == '\t' }) {
		if ip := net.ParseIP(f); ip != nil {
			out = append(out, ip.String())
			continue
		}
		if _, n, err := net.ParseCIDR(f); err == nil {
			out = append(out, n.String())
			continue
		}
		return nil, fmt.Errorf("%q isn't an IP address or range", f)
	}
	if len(out) > 50 {
		return nil, fmt.Errorf("at most 50 addresses")
	}
	return out, nil
}

func authFile(domain string) string  { return authDir + "/" + domain }
func allowConf(domain string) string { return "/etc/nginx/conf.d/skiff-allow-" + domain + ".conf" }

// allowVar is the Nginx variable that is 1 for the site's allowed addresses.
func allowVar(domain string) string {
	return "$skiff_allow_" + regexp.MustCompile(`[^a-z0-9]`).ReplaceAllString(strings.ToLower(domain), "_")
}

// protectBlock asks for the password unless the address is allowed or it's
// a Let's Encrypt check. ("off" in auth_basic's variable turns it off.)
func protectBlock(site store.Site) string {
	var b strings.Builder
	fmt.Fprintf(&b, "    %s\n    set $skiff_auth \"%s\";\n", protectBegin, site.Domain)
	fmt.Fprintf(&b, "    if (%s) { set $skiff_auth off; }\n", allowVar(site.Domain))
	fmt.Fprintf(&b, `    if ($request_uri ~ "^/\.well-known/acme-challenge/") { set $skiff_auth off; }
    auth_basic $skiff_auth;
    auth_basic_user_file %s;
    %s
`, authFile(site.Domain), protectEnd)
	return b.String()
}

func allowConfig(site store.Site) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# Managed by Skiff: addresses that can open %s without its password.\n# This server itself is one (Skiff's speed test, health checks).\ngeo %s {\n    default 0;\n    127.0.0.1 1;\n    ::1 1;\n", site.Domain, allowVar(site.Domain))
	for _, ip := range site.Protect.AllowIPs {
		fmt.Fprintf(&b, "    %s 1;\n", ip)
	}
	b.WriteString("}\n")
	return b.String()
}

// ApplyProtect turns the site's password protection on (or updates it), or
// off when site.Protect is nil. Nginx's config is put back if it rejects it.
func (d *Deployer) ApplyProtect(ctx context.Context, w io.Writer, site store.Site) error {
	if err := checkDomainPath(site.Domain); err != nil {
		return err
	}
	q := shell.Quote
	if site.Protect == nil {
		step(w, "Removing password protection")
		if err := d.setNginxBlock(ctx, w, NginxConfigPath(site.Domain), protectBegin, protectEnd, "", "password protection"); err != nil {
			return err
		}
		return d.run(ctx, w, fmt.Sprintf("rm -f %s %s\nnginx -t && service nginx reload\necho \"%s is public again.\"", q(authFile(site.Domain)), q(allowConf(site.Domain)), site.Domain), executor.Options{})
	}
	p := site.Protect
	if !ValidProtectUser(p.Username) || !strings.HasPrefix(p.Hash, "$2") || strings.ContainsAny(p.Hash, ":\n") {
		return fmt.Errorf("invalid username or password hash")
	}
	if _, err := ParseAllowIPs(strings.Join(p.AllowIPs, " ")); err != nil {
		return err
	}
	step(w, "Asking for a password on %s", site.Domain)
	allow := allowConfig(site)
	files := fmt.Sprintf(`install -d -o root -g www-data -m 750 %[1]s
umask 027
printf '%%s:%%s\n' %[2]s "$SKIFF_HASH" > %[3]s.tmp
chgrp www-data %[3]s.tmp
mv -f %[3]s.tmp %[3]s
ALLOW=%[4]s
if [ -n "$SKIFF_ALLOW" ]; then printf '%%s' "$SKIFF_ALLOW" > "$ALLOW"; chmod 644 "$ALLOW"; else rm -f "$ALLOW"; fi
echo "Login: %[5]s"`, authDir, q(p.Username), q(authFile(site.Domain)), q(allowConf(site.Domain)), p.Username)
	if err := d.run(ctx, w, files, executor.Options{Env: []string{"SKIFF_HASH=" + p.Hash, "SKIFF_ALLOW=" + allow}}); err != nil {
		return err
	}
	if err := d.setNginxBlock(ctx, w, NginxConfigPath(site.Domain), protectBegin, protectEnd, protectBlock(site), "password protection"); err != nil {
		_ = d.run(ctx, io.Discard, "rm -f "+q(allowConf(site.Domain)), executor.Options{})
		return err
	}
	if len(p.AllowIPs) > 0 {
		fmt.Fprintf(w, "No password needed from: %s\n", strings.Join(p.AllowIPs, ", "))
	}
	return nil
}

// removeProtectFiles deletes a domain's protection files (site deleted or
// moved to another domain).
func removeProtectFiles(domain string) string {
	return fmt.Sprintf("rm -f %s %s", shell.Quote(authFile(domain)), shell.Quote(allowConf(domain)))
}

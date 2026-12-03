package laravel

import (
	"context"
	"fmt"
	"io"
	"regexp"
	"strings"

	"skiff/internal/executor"
	"skiff/internal/shell"
	"skiff/internal/store"
)

// Changing a site's domain. Everything on the server is named after the
// domain: the site folder, its git cache, Nginx config, systemd units, the
// app's start script and the certificate. A change moves or rewrites each.
//
// Releases link to shared/ (.env, storage/, the SQLite file) by absolute
// path, and Laravel's config cache and Python virtualenvs contain absolute
// paths too. So the folder is moved and a link is left at the old path,
// which keeps the live release working until the site is deployed again at
// its new path; that deploy removes the link (dropOldPathLinks). Until then
// the old domain's folder name is taken, so no other site can be created on
// it (see OldPathInUse).

// MoveSite moves a deployed site's folder and git cache from site.Domain to
// newDomain, leaving a link at the old folder, and repoints the releases'
// links to shared/. The site's processes are stopped first (FinishMove starts
// them under the new name). Nothing changes if the move can't happen: the old
// folder must exist and the new one mustn't.
func (d *Deployer) MoveSite(ctx context.Context, w io.Writer, site store.Site, newDomain string) error {
	old := site.Domain
	if err := checkDomainPath(old); err != nil {
		return err
	}
	if err := checkDomainPath(newDomain); err != nil {
		return err
	}
	q := shell.Quote
	vars := fmt.Sprintf("OLD=%s\nNEW=%s\n", q(SitePath(old)), q(SitePath(newDomain)))

	check := vars + `if [ ! -d "$OLD" ] || [ -L "$OLD" ]; then echo "There's nothing deployed at $OLD." >&2; exit 1; fi
if [ -e "$NEW" ] || [ -L "$NEW" ]; then echo "$NEW already exists. Is another site using that domain?" >&2; exit 1; fi`
	if err := d.run(ctx, w, check, executor.Options{}); err != nil {
		return err
	}

	step(w, "Stopping %s's background processes", old)
	if err := d.RemoveProcesses(ctx, w, old); err != nil {
		return err
	}

	step(w, "Moving %s to %s", SitePath(old), SitePath(newDomain))
	move := vars + fmt.Sprintf(`OCACHE=%[1]s
NCACHE=%[2]s
mv -T -- "$OLD" "$NEW"
# The live release still refers to the old folder until the next deploy.
ln -s -- "$NEW" "$OLD"
echo "Moved; $OLD links to $NEW until the site is deployed again"
if [ -d "$OCACHE" ]; then
    rm -rf -- "$NCACHE"
    mv -T -- "$OCACHE" "$NCACHE"
fi`, q(repoCachePath(old)), q(repoCachePath(newDomain)))
	if err := d.run(ctx, w, move, executor.Options{}); err != nil {
		return err
	}

	// Links to shared/ (and the like) in each release, as the site user who
	// made them. If this fails, the link at the old folder still covers them.
	relink := vars + `n=0
while IFS= read -r l; do
    t="$(readlink -- "$l")"
    ln -sfn -- "$NEW${t#"$OLD"}" "$l"
    n=$((n + 1))
done < <(find "$NEW" -maxdepth 4 -type l -lname "$OLD/*")
echo "Repointed $n link(s) to the new folder"`
	if err := d.run(ctx, w, relink, executor.Options{User: SiteUser}); err != nil {
		fmt.Fprintf(w, "Couldn't repoint the releases' links (%v); the link at the old folder keeps them working.\n", err)
	}
	return nil
}

// SwitchNginx serves site (already carrying its new domain) with a fresh,
// plain-HTTP config and removes the old domain's, so the old domain is no
// longer served. Custom edits to the old config aren't carried over: it
// named the old domain and its certificate.
func (d *Deployer) SwitchNginx(ctx context.Context, w io.Writer, site store.Site, oldDomain string) error {
	step(w, "Switching Nginx from %s to %s", oldDomain, site.Domain)
	q := shell.Quote
	site.HTTPS = false
	script := fmt.Sprintf(`cat > %[1]s
ln -sfn %[1]s %[2]s
rm -f %[3]s %[4]s
`+removeAliasesNginx(oldDomain)+`
`+removeProtectFiles(oldDomain)+`
nginx -t
service nginx reload
echo "Serving %[5]s; %[6]s is no longer served"`,
		q(NginxConfigPath(site.Domain)), q(nginxEnabledPath(site.Domain)),
		q(nginxEnabledPath(oldDomain)), q(NginxConfigPath(oldDomain)), site.Domain, oldDomain)
	if site.IsLaravel() {
		script += "\nservice php" + site.PHPVersion + "-fpm reload"
	}
	if err := d.run(ctx, w, script, executor.Options{Stdin: strings.NewReader(NginxConfig(site))}); err != nil {
		return err
	}
	d.restoreNginxExtras(ctx, w, site)
	return nil
}

// FinishMove completes a domain change once MoveSite has run and site
// carries the new domain: the .env follows the new address, Laravel's config
// cache is rebuilt (and dropped from older releases, which would point at the
// old folder), the site's processes start under their new names, and the old
// domain's certificate is deleted.
func (d *Deployer) FinishMove(ctx context.Context, w io.Writer, site store.Site, oldDomain string, hadHTTPS bool) error {
	if !site.IsStatic() {
		step(w, "Updating .env for %s", site.Domain)
		content, err := d.ReadEnv(ctx, site)
		if err != nil {
			return fmt.Errorf("read .env: %w", err)
		}
		if strings.TrimSpace(content) == "" {
			fmt.Fprintln(w, "No .env yet; nothing to change")
		} else {
			next, changed := EnvForDomainChange(content, oldDomain, site.Domain, site.Scheme())
			if len(changed) == 0 {
				fmt.Fprintln(w, "Nothing in .env refers to the old domain")
			} else {
				if err := d.WriteEnv(ctx, site, next); err != nil {
					return fmt.Errorf("write .env: %w", err)
				}
				fmt.Fprintf(w, "Updated %s\n", strings.Join(changed, ", "))
			}
		}
	}
	if site.IsLaravel() {
		// Older releases' cached config holds the old folder's paths; without
		// it they read .env directly, so a rollback still works.
		drop := fmt.Sprintf(`OLD=%s
n=0
for f in "$(dirname "$(readlink -f current)")"/*/bootstrap/cache/config.php; do
    case "$f" in "$(readlink -f current)"/*) continue ;; esac
    if [ -f "$f" ] && grep -qF -- "$OLD/" "$f"; then rm -f -- "$f"; n=$((n + 1)); fi
done
[ "$n" = 0 ] || echo "Cleared the config cache of $n older release(s)"`, shell.Quote(SitePath(oldDomain)))
		if err := d.run(ctx, w, "cd "+shell.Quote(SitePath(site.Domain))+"\n"+drop, executor.Options{User: SiteUser}); err != nil {
			fmt.Fprintf(w, "Couldn't clear older releases' config caches: %v\n", err)
		}
	}

	if site.Reverb {
		if _, err := d.RefreshReverb(ctx, w, site); err != nil {
			fmt.Fprintf(w, "Reverb didn't start at the new domain (%v); the deploy that follows tries again.\n", err)
		}
	}
	if site.Octane && site.IsLaravel() {
		if err := d.ServeOctane(ctx, w, site); err != nil {
			fmt.Fprintf(w, "Octane didn't start at the new domain (%v); PHP-FPM serves the site, and the deploy that follows tries again.\n", err)
		}
	}

	switch {
	case site.HasApp():
		if err := d.StartApp(ctx, w, site); err != nil {
			return fmt.Errorf("start the app: %w", err)
		}
		if err := d.RefreshRustQueue(ctx, w, site); err != nil {
			return fmt.Errorf("queue workers/scheduler: %w", err)
		}
	case site.IsLaravel() && (site.WorkerCount > 0 || site.Scheduler):
		if err := d.ApplyLaravelProcesses(ctx, w, site); err != nil {
			return fmt.Errorf("queue workers/scheduler: %w", err)
		}
	}
	if err := d.RestartDaemons(ctx, w, site); err != nil {
		return fmt.Errorf("daemons: %w", err)
	}
	if len(site.Crons) > 0 {
		if err := d.ApplyCrons(ctx, w, site); err != nil {
			return fmt.Errorf("cron jobs: %w", err)
		}
	}

	if hadHTTPS {
		step(w, "Deleting %s's certificate", oldDomain)
		if err := d.run(ctx, w, d.deleteCertScript(oldDomain), executor.Options{}); err != nil {
			fmt.Fprintf(w, "Couldn't delete it (%v); remove it later with: certbot delete --cert-name %s\n", err, oldDomain)
		}
	}
	return nil
}

// EnvForDomainChange points a site's .env at its new domain: APP_URL becomes
// scheme://newDomain, the old domain becomes the new one in variables that
// hold the site's own address (as for environments: mail, database and cache
// settings keep theirs), and paths into the old site folder move to the new
// one. It returns the new content and the names of the variables it changed.
func EnvForDomainChange(content, oldDomain, newDomain, scheme string) (string, []string) {
	domainRe := regexp.MustCompile(`(^|[^A-Za-z0-9-])` + regexp.QuoteMeta(oldDomain) + `($|[^A-Za-z0-9-])`)
	oldPath, newPath := SitePath(oldDomain)+"/", SitePath(newDomain)+"/"
	var changed []string
	lines := strings.Split(content, "\n")
	for i, line := range lines {
		m := envLineRe.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		key, val := m[2], m[4]
		next := strings.ReplaceAll(val, oldPath, newPath)
		switch {
		case key == "APP_URL":
			next = scheme + "://" + newDomain
		case hostKeyRe.MatchString(key) && !keepKeysRe.MatchString(key):
			next = domainRe.ReplaceAllString(next, "${1}"+newDomain+"${2}")
		}
		if next != val {
			lines[i] = m[1] + key + m[3] + next
			changed = append(changed, key)
		}
	}
	return strings.Join(lines, "\n"), changed
}

// dropOldPathLinks removes links left at old site folders (by MoveSite) that
// point at dir, once nothing needs them.
func dropOldPathLinks(dir string) string {
	return fmt.Sprintf(`find %s -maxdepth 1 -type l -lname %s -print -delete | sed 's#^#Removed the old-domain link #'`,
		shell.Quote(SitesRoot), shell.Quote(dir))
}

// OldPathInUse reports whether a site folder for domain exists only as a
// link to another site's folder (left by a domain change): the domain can't
// be used for a site until that site is deployed again.
func (d *Deployer) OldPathInUse(ctx context.Context, domain string) (string, bool) {
	var out strings.Builder
	_ = d.Exec.Run(ctx, "readlink -- "+shell.Quote(SitePath(domain))+" 2>/dev/null || true", executor.Options{}, &out)
	target := strings.TrimSpace(out.String())
	if target == "" || !strings.HasPrefix(target, SitesRoot+"/") {
		return "", false
	}
	return strings.TrimPrefix(target, SitesRoot+"/"), true
}

// checkDomainPath guards the folder and file names built from a domain.
func checkDomainPath(domain string) error {
	if domain == "" || strings.ContainsAny(domain, "/ \\'\"$`") || strings.HasPrefix(domain, ".") || strings.Contains(domain, "..") {
		return fmt.Errorf("unexpected domain %q", domain)
	}
	return nil
}

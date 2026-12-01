package web

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"skiff/internal/laravel"
	"skiff/internal/store"
)

// The Domains page: the site's domain and HTTPS, its other domains
// (aliases), and changing its domain.

// domainTaken explains why domain can't be used by a site or alias, or "".
func (s *Server) domainTaken(ctx context.Context, domain string) string {
	if domain == s.panelHTTPSDomain() {
		return domain + " is where this panel is served. Use a different domain."
	}
	owner, ok, err := s.st.DomainOwner(domain)
	if err != nil {
		return "Couldn't check the domain: " + err.Error()
	}
	if ok {
		if owner.Domain == domain {
			return "A site for " + domain + " already exists."
		}
		return domain + " is already another domain of " + owner.Domain + "."
	}
	return s.oldDomainInUse(ctx, domain)
}

func (s *Server) siteDomainsPage(w http.ResponseWriter, r *http.Request, sess store.Session) {
	site, ok := s.siteFromPath(w, r)
	if !ok {
		return
	}
	d := s.siteBase(site)
	d.HTTPSEligible, d.HTTPSReason = laravel.HTTPSEligible(site.Domain)
	if d.HTTPSEligible {
		d.Cloudflare = s.behindCloudflare(r.Context(), site.Domain)
	}
	d.ACMEEmail, _ = s.st.Setting(keyACMEEmail)
	d.ACMEStaging = s.cfg.ACMEServer != ""
	d.MaxAliases = laravel.MaxAliases
	if site.DeployedAt != nil && !s.cfg.DryRun {
		ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
		defer cancel()
		if site.HTTPS {
			if t, err := s.deployer.CertExpiry(ctx, site); err == nil {
				d.CertExpires = &t
				d.CertDaysLeft = int(time.Until(t).Hours() / 24)
			}
			if names, err := s.deployer.CertNames(ctx, site); err == nil {
				for _, dom := range site.AllDomains() {
					if !slices.Contains(names, dom) {
						d.CertMissing = append(d.CertMissing, dom)
					}
				}
			}
		}
		if names, err := s.deployer.ServedNames(ctx, site); err == nil {
			d.HandAdded = handAdded(site, names)
		}
	}
	s.render(w, r, "site_domains", http.StatusOK, sitePageFor(sess, site, "domains", "Domains", d))
}

// handAdded lists names Nginx serves for the site that Skiff doesn't know
// about (added to server_name by hand).
func handAdded(site store.Site, served []string) []string {
	var out []string
	known := site.AllDomains()
	for _, n := range served {
		if !slices.Contains(known, n) && strings.Contains(n, ".") && validDomain(n) {
			out = append(out, n)
		}
	}
	return out
}

func (s *Server) domainsURL(site store.Site) string { return s.siteURL(site) + "/domains" }

// addAlias adds another domain to the site: served as the site, or
// redirected to it.
func (s *Server) addAlias(w http.ResponseWriter, r *http.Request, _ store.Session) {
	site, ok := s.siteFromPath(w, r)
	if !ok {
		return
	}
	back := s.domainsURL(site) + "#aliases"
	fail := func(msg string) {
		setFlash(w, "err", msg)
		redirect(w, r, back)
	}
	dom := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(r.FormValue("domain"))), ".")
	dom = strings.TrimPrefix(strings.TrimPrefix(dom, "https://"), "http://")
	redirectTo := r.FormValue("mode") == "redirect"
	switch {
	case !validDomain(dom):
		fail("Enter a domain like www.example.com.")
		return
	case dom == site.Domain:
		fail("That's the site's own domain.")
		return
	case len(site.Aliases) >= laravel.MaxAliases:
		fail(fmt.Sprintf("A site can have up to %d other domains.", laravel.MaxAliases))
		return
	}
	if msg := s.domainTaken(r.Context(), dom); msg != "" {
		fail(msg)
		return
	}
	if site.HTTPS {
		if ok, why := laravel.HTTPSEligible(dom); !ok {
			fail(site.Domain + " uses HTTPS, so its other domains need certificates too. " + why)
			return
		}
	}
	alias := store.Alias{Domain: dom, Redirect: redirectTo}
	if site.DeployedAt == nil {
		if err := s.st.SetSiteAliases(site.ID, append(site.Aliases, alias)); err != nil {
			s.serverError(w, err)
			return
		}
		setFlash(w, "ok", "Added "+dom+". It's served from the first deploy.")
		redirect(w, r, back)
		return
	}
	what := "Serve " + dom + " as " + site.Domain
	if redirectTo {
		what = "Redirect " + dom + " to " + site.Domain
	}
	email, _ := s.st.Setting(keyACMEEmail)
	s.enqueueSiteJob(w, r, site, "aliases", what, func(ctx context.Context, log io.Writer, cur store.Site) error {
		prev := s.adoptHandAdded(ctx, log, cur)
		next := cur
		next.Aliases = append(slices.Clone(prev), alias)
		if err := s.st.SetSiteAliases(cur.ID, next.Aliases); err != nil {
			return err
		}
		if err := s.deployer.ApplyAliases(ctx, log, next, email); err != nil {
			// Leave things as they were rather than serve a domain without a
			// valid certificate.
			fmt.Fprintf(log, "\nTaking %s off again.\n", dom)
			cur.Aliases = prev
			if serr := s.st.SetSiteAliases(cur.ID, prev); serr != nil {
				return serr
			}
			if rerr := s.deployer.ApplyAliases(ctx, log, cur, email); rerr != nil {
				fmt.Fprintf(log, "Couldn't restore the previous domains: %v\n", rerr)
			}
			return err
		}
		fmt.Fprintf(log, "\n%s %s.\n", map[bool]string{true: dom + " now redirects to", false: dom + " now serves"}[redirectTo], next.Scheme()+"://"+cur.Domain)
		return nil
	})
}

// adoptHandAdded records names someone added to the site's server_name by
// hand as served aliases, so changing the aliases doesn't drop them.
func (s *Server) adoptHandAdded(ctx context.Context, log io.Writer, site store.Site) []store.Alias {
	if s.cfg.DryRun {
		return site.Aliases // nothing runs, so there's no config to read
	}
	names, err := s.deployer.ServedNames(ctx, site)
	if err != nil {
		return site.Aliases
	}
	extra := handAdded(site, names)
	if len(extra) == 0 {
		return site.Aliases
	}
	out := slices.Clone(site.Aliases)
	for _, n := range extra {
		if msg := s.domainTaken(ctx, n); msg != "" {
			fmt.Fprintf(log, "Leaving out %s, which was in the Nginx config: %s\n", n, msg)
			continue
		}
		out = append(out, store.Alias{Domain: n})
		fmt.Fprintf(log, "Keeping %s, added to the Nginx config by hand, as one of the site's domains.\n", n)
	}
	if err := s.st.SetSiteAliases(site.ID, out); err != nil {
		return site.Aliases
	}
	return out
}

// aliasAction removes an alias, or switches it between serving the site and
// redirecting to it.
func (s *Server) aliasAction(w http.ResponseWriter, r *http.Request, _ store.Session) {
	site, ok := s.siteFromPath(w, r)
	if !ok {
		return
	}
	dom := strings.TrimSpace(r.FormValue("domain"))
	action := r.PathValue("action")
	i := slices.IndexFunc(site.Aliases, func(a store.Alias) bool { return a.Domain == dom })
	if i < 0 || (action != "remove" && action != "toggle") {
		setFlash(w, "err", dom+" isn't one of the site's domains.")
		redirect(w, r, s.domainsURL(site)+"#aliases")
		return
	}
	next := slices.Clone(site.Aliases)
	title := "Remove " + dom + " from " + site.Domain
	if action == "remove" {
		next = slices.Delete(next, i, i+1)
	} else {
		next[i].Redirect = !next[i].Redirect
		title = map[bool]string{true: "Redirect " + dom + " to " + site.Domain, false: "Serve " + dom + " as " + site.Domain}[next[i].Redirect]
	}
	if site.DeployedAt == nil {
		if err := s.st.SetSiteAliases(site.ID, next); err != nil {
			s.serverError(w, err)
			return
		}
		setFlash(w, "ok", "Saved.")
		redirect(w, r, s.domainsURL(site)+"#aliases")
		return
	}
	email, _ := s.st.Setting(keyACMEEmail)
	s.enqueueSiteJob(w, r, site, "aliases", title, func(ctx context.Context, log io.Writer, cur store.Site) error {
		s.adoptHandAdded(ctx, log, cur)
		cur, err := s.st.Site(cur.ID)
		if err != nil {
			return err
		}
		j := slices.IndexFunc(cur.Aliases, func(a store.Alias) bool { return a.Domain == dom })
		if j < 0 {
			return fmt.Errorf("%s isn't one of the site's domains any more", dom)
		}
		if action == "remove" {
			cur.Aliases = slices.Delete(cur.Aliases, j, j+1)
		} else {
			cur.Aliases[j].Redirect = !cur.Aliases[j].Redirect
		}
		if err := s.st.SetSiteAliases(cur.ID, cur.Aliases); err != nil {
			return err
		}
		if err := s.deployer.ApplyAliases(ctx, log, cur, email); err != nil {
			if action == "remove" {
				// Nginx no longer serves it; only the certificate still lists it.
				fmt.Fprintf(log, "\n%s is no longer served, but the certificate couldn't be renewed without it (%v). It's harmless; it drops out at the next change.\n", dom, err)
				return nil
			}
			return err
		}
		return nil
	})
}

// renewCert gets the site's certificate to cover all its domains again.
func (s *Server) renewCert(w http.ResponseWriter, r *http.Request, _ store.Session) {
	site, ok := s.siteFromPath(w, r)
	if !ok {
		return
	}
	if !site.HTTPS {
		setFlash(w, "err", "The site doesn't use HTTPS.")
		redirect(w, r, s.domainsURL(site))
		return
	}
	email, _ := s.st.Setting(keyACMEEmail)
	s.enqueueSiteJob(w, r, site, "https", "Renew the certificate for "+site.Domain, func(ctx context.Context, log io.Writer, cur store.Site) error {
		return s.deployer.ApplyAliases(ctx, log, cur, email)
	})
}

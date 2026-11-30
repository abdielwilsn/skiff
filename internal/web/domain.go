package web

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"skiff/internal/laravel"
	"skiff/internal/store"
)

// changeDomain moves a site to another domain (see laravel.MoveSite). A site
// that was never deployed has nothing on the server, so only its record
// changes. Otherwise a job moves the files, switches Nginx, updates .env and
// restarts the site's processes, optionally gets a certificate for the new
// domain, and then deploys the site at its new path.
func (s *Server) changeDomain(w http.ResponseWriter, r *http.Request, _ store.Session) {
	site, ok := s.siteFromPath(w, r)
	if !ok {
		return
	}
	back := s.siteURL(site) + "/settings#domain"
	fail := func(msg string) {
		setFlash(w, "err", msg)
		redirect(w, r, back)
	}
	to := strings.ToLower(strings.TrimSpace(r.FormValue("domain")))
	from := site.Domain
	switch {
	case !validDomain(to):
		fail("Enter a domain like use.example.com.")
		return
	case to == from:
		fail("That's the site's domain already.")
		return
	case to == s.panelHTTPSDomain():
		fail(to + " is where this panel is served. Use a different domain.")
		return
	case r.FormValue("confirm") != "1":
		fail("Tick the box to confirm the change.")
		return
	}
	if _, err := s.st.SiteByDomain(to); err == nil {
		fail("A site for " + to + " already exists.")
		return
	} else if !errors.Is(err, store.ErrNotFound) {
		s.serverError(w, err)
		return
	}
	if msg := s.oldDomainInUse(r.Context(), to); msg != "" {
		fail(msg)
		return
	}
	if busy, _ := s.st.HasActiveJob(site.ID); busy {
		fail("Wait for the running job to finish first.")
		return
	}

	if site.DeployedAt == nil {
		if err := s.st.ChangeSiteDomain(site.ID, from, to); err != nil {
			if errors.Is(err, store.ErrDuplicate) {
				fail("A site for " + to + " already exists.")
				return
			}
			s.serverError(w, err)
			return
		}
		setFlash(w, "ok", "The site's domain is now "+to+".")
		redirect(w, r, back)
		return
	}

	wantHTTPS := r.FormValue("https") == "1"
	email, _ := s.st.Setting(keyACMEEmail)
	siteID := site.ID
	var moved bool
	id, err := s.runner.Enqueue(&siteID, "domain", "Change domain: "+from+" → "+to,
		func(ctx context.Context, log io.Writer) error {
			cur, err := s.st.Site(siteID)
			if err != nil {
				return err
			}
			if cur.Domain != from {
				return fmt.Errorf("the site's domain changed to %s since the page was loaded", cur.Domain)
			}
			hadHTTPS := cur.HTTPS
			if err := s.deployer.MoveSite(ctx, log, cur, to); err != nil {
				return fmt.Errorf("%w\n\nNothing was moved; %s still serves the site", err, from)
			}
			// From here the files are at the new domain's folder: record it.
			if err := s.st.ChangeSiteDomain(siteID, from, to); err != nil {
				return fmt.Errorf("the files moved to %s, but the panel couldn't record the new domain: %w", laravel.SitePath(to), err)
			}
			moved = true
			cur.Domain, cur.HTTPS = to, false
			if err := s.deployer.SwitchNginx(ctx, log, cur, from); err != nil {
				return fmt.Errorf("%w\n\nThe site is now %s; deploy it to write its Nginx config again", err, to)
			}
			if err := s.deployer.FinishMove(ctx, log, cur, from, hadHTTPS); err != nil {
				return fmt.Errorf("%w\n\nThe site is now %s; the deploy that follows a domain change will start it again", err, to)
			}
			if wantHTTPS {
				if ok, why := laravel.HTTPSEligible(to); !ok {
					fmt.Fprintf(log, "\nNot enabling HTTPS: %s\n", why)
				} else if err := s.deployer.EnableHTTPS(ctx, log, cur, email); err != nil {
					fmt.Fprintf(log, "\nThe domain changed, but HTTPS couldn't be enabled for %s:\n%v\n\nFix that, then press Enable HTTPS on the site's settings.\n", to, err)
				} else {
					_ = s.st.SetSiteHTTPS(siteID, true)
				}
			}
			fmt.Fprintf(log, "\n%s is now %s. Deploying it at its new path next.\n", from, to)
			return nil
		},
		func(err error) {
			if !moved {
				return
			}
			// Rebuild at the new path; this also removes the old folder's link.
			if cur, gerr := s.st.Site(siteID); gerr == nil {
				_, _ = s.startDeploy(cur, "after the domain change")
			}
		})
	if err != nil {
		s.serverError(w, err)
		return
	}
	redirect(w, r, "/jobs/"+strconv.FormatInt(id, 10))
}

// oldDomainInUse explains why domain can't be used yet when another site
// recently moved away from it and its folder still links to that site's new
// one (until that site is deployed again); "" if it can be used.
func (s *Server) oldDomainInUse(ctx context.Context, domain string) string {
	if s.cfg.DryRun {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	owner, inUse := s.deployer.OldPathInUse(ctx, domain)
	if !inUse {
		return ""
	}
	return domain + " was " + owner + "'s domain until recently, and its folder still links to " + owner + " until that site is deployed again. Deploy " + owner + " first."
}

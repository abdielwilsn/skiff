package web

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"skiff/internal/laravel"
	"skiff/internal/store"
)

// The Processes page: everything a site keeps running (its app server,
// queue workers and scheduler, daemons, Reverb, Octane), plus maintenance
// mode and search, which change how those behave.

func (s *Server) siteProcessesPage(w http.ResponseWriter, r *http.Request, sess store.Session) {
	site, ok := s.siteFromPath(w, r)
	if !ok {
		return
	}
	d := s.siteBase(site)
	d.MaxWorkers = laravel.MaxWorkers
	d.MaxDaemons = laravel.MaxDaemons
	d.MaxDaemonProcesses = laravel.MaxDaemonProcesses
	if site.DeployedAt != nil && !s.cfg.DryRun && (site.HasApp() || site.IsLaravel() || len(site.Crons) > 0) {
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		d.Process, _ = s.deployer.Status(ctx, site)
		if len(site.Daemons) > 0 {
			d.DaemonsRunning, _ = s.deployer.DaemonStatus(ctx, site)
		}
		d.CronStates, _ = s.deployer.CronStatus(ctx, site)
		cancel()
	}
	d.MaxCrons = laravel.MaxCrons
	s.render(w, r, "site_processes", http.StatusOK, sitePageFor(sess, site, "processes", "Processes", d))
}

func (s *Server) processesURL(site store.Site) string { return s.siteURL(site) + "/processes" }

// saveDaemon adds a daemon or changes one ("original" names the one being
// edited) and applies the site's daemons.
func (s *Server) saveDaemon(w http.ResponseWriter, r *http.Request, _ store.Session) {
	site, ok := s.siteFromPath(w, r)
	if !ok {
		return
	}
	back := s.processesURL(site) + "#daemons"
	fail := func(msg string) {
		setFlash(w, "err", msg)
		redirect(w, r, back)
	}
	dm := store.Daemon{
		Name:    strings.ToLower(strings.TrimSpace(r.FormValue("name"))),
		Command: strings.TrimSpace(r.FormValue("command")),
	}
	dm.Processes, _ = strconv.Atoi(strings.TrimSpace(r.FormValue("processes")))
	original := strings.TrimSpace(r.FormValue("original"))
	next := slices.Clone(site.Daemons)
	at := slices.IndexFunc(next, func(x store.Daemon) bool { return x.Name == original })
	switch {
	case !laravel.ValidDaemonName(dm.Name):
		fail("Name the daemon with lowercase letters, digits and dashes, like horizon or pulse-check.")
		return
	case !laravel.ValidStartCommand(dm.Command):
		fail("Enter the command to keep running, on one line, like php artisan horizon.")
		return
	case dm.Processes < 1 || dm.Processes > laravel.MaxDaemonProcesses:
		fail(fmt.Sprintf("Run between 1 and %d processes.", laravel.MaxDaemonProcesses))
		return
	case original != "" && at < 0:
		fail("That daemon doesn't exist any more.")
		return
	case original == "" && len(next) >= laravel.MaxDaemons:
		fail(fmt.Sprintf("A site can have up to %d daemons.", laravel.MaxDaemons))
		return
	}
	for i, x := range next {
		if x.Name == dm.Name && i != at {
			fail("There's already a daemon called " + dm.Name + ".")
			return
		}
	}
	if at >= 0 {
		next[at] = dm
	} else {
		next = append(next, dm)
	}
	if err := s.st.SetSiteDaemons(site.ID, next); err != nil {
		s.serverError(w, err)
		return
	}
	if site.DeployedAt == nil {
		setFlash(w, "ok", "Saved. "+dm.Name+" starts after the first deploy.")
		redirect(w, r, back)
		return
	}
	s.enqueueSiteJob(w, r, site, "daemons", "Run "+dm.Name+" for "+site.Domain, func(ctx context.Context, log io.Writer, cur store.Site) error {
		return s.deployer.ApplyDaemons(ctx, log, cur)
	})
}

// daemonAction deletes a daemon, or restarts all of them.
func (s *Server) daemonAction(w http.ResponseWriter, r *http.Request, _ store.Session) {
	site, ok := s.siteFromPath(w, r)
	if !ok {
		return
	}
	back := s.processesURL(site) + "#daemons"
	switch r.PathValue("action") {
	case "delete":
		name := r.FormValue("daemon")
		next := slices.DeleteFunc(slices.Clone(site.Daemons), func(x store.Daemon) bool { return x.Name == name })
		if len(next) == len(site.Daemons) {
			setFlash(w, "err", "That daemon doesn't exist any more.")
			redirect(w, r, back)
			return
		}
		if err := s.st.SetSiteDaemons(site.ID, next); err != nil {
			s.serverError(w, err)
			return
		}
		if site.DeployedAt == nil {
			setFlash(w, "ok", "Removed "+name+".")
			redirect(w, r, back)
			return
		}
		s.enqueueSiteJob(w, r, site, "daemons", "Stop "+name+" for "+site.Domain, func(ctx context.Context, log io.Writer, cur store.Site) error {
			return s.deployer.ApplyDaemons(ctx, log, cur)
		})
	case "restart":
		if site.DeployedAt == nil || len(site.Daemons) == 0 {
			setFlash(w, "err", "There's nothing running to restart.")
			redirect(w, r, back)
			return
		}
		s.enqueueSiteJob(w, r, site, "daemons", "Restart daemons for "+site.Domain, func(ctx context.Context, log io.Writer, cur store.Site) error {
			return s.deployer.ApplyDaemons(ctx, log, cur)
		})
	default:
		http.NotFound(w, r)
	}
}

// setMaintenance puts a deployed site into maintenance mode or brings it
// back up.
func (s *Server) setMaintenance(w http.ResponseWriter, r *http.Request, _ store.Session) {
	site, ok := s.siteFromPath(w, r)
	if !ok {
		return
	}
	on := r.FormValue("on") == "1"
	if site.DeployedAt == nil {
		setFlash(w, "err", "Deploy the site first.")
		redirect(w, r, s.siteURL(site))
		return
	}
	secret := ""
	title := "Bring " + site.Domain + " back up"
	if on {
		secret = randomHex(12)
		title = "Put " + site.Domain + " into maintenance mode"
	}
	s.enqueueSiteJob(w, r, site, "maintenance", title, func(ctx context.Context, log io.Writer, cur store.Site) error {
		if err := s.deployer.SetMaintenance(ctx, log, cur, secret); err != nil {
			return err
		}
		if err := s.st.SetSiteMaintenance(cur.ID, secret); err != nil {
			return err
		}
		if on {
			fmt.Fprintf(log, "\nVisitors now get a 503 \"back soon\" page. To use the site yourself meanwhile, open:\n  %s://%s/%s\n(it sets a cookie that lets you through).\n", cur.Scheme(), cur.Domain, secret)
		} else {
			fmt.Fprintln(log, "\nThe site is back up.")
		}
		return nil
	})
}

// useSearch points a deployed site at the server's Meilisearch or Typesense,
// with a key of its own.
func (s *Server) useSearch(w http.ResponseWriter, r *http.Request, _ store.Session) {
	site, ok := s.siteFromPath(w, r)
	if !ok {
		return
	}
	engine := r.FormValue("engine")
	key := s.searchKey(engine)
	fail := func(msg string) {
		setFlash(w, "err", msg)
		redirect(w, r, s.siteURL(site))
	}
	switch {
	case engine != store.SearchMeilisearch && engine != store.SearchTypesense:
		fail("Choose Meilisearch or Typesense.")
		return
	case key == "":
		fail("Install " + laravel.SearchLabel(engine) + " on the Databases page first.")
		return
	case site.IsStatic():
		fail("Static sites can't use a search engine from the server.")
		return
	case site.DeployedAt == nil:
		fail("Deploy the site first.")
		return
	}
	s.enqueueSiteJob(w, r, site, "search", "Use "+laravel.SearchLabel(engine)+" for "+site.Domain,
		func(ctx context.Context, log io.Writer, cur store.Site) error {
			if err := s.deployer.UseSearch(ctx, log, cur, engine, key); err != nil {
				return err
			}
			if err := s.st.SetSiteSearch(cur.ID, engine); err != nil {
				return err
			}
			cur.Search = engine
			return s.restartForEnv(ctx, log, cur)
		})
}

// restartForEnv restarts the site's long-running processes, which read the
// environment when they start.
func (s *Server) restartForEnv(ctx context.Context, log io.Writer, cur store.Site) error {
	if cur.HasApp() {
		if err := s.deployer.StartApp(ctx, log, cur); err != nil {
			return err
		}
	}
	if cur.IsLaravel() && (cur.WorkerCount > 0 || cur.Scheduler) {
		if err := s.deployer.ApplyLaravelProcesses(ctx, log, cur); err != nil {
			return err
		}
	}
	if cur.IsLaravel() && cur.Reverb {
		if _, err := s.deployer.RefreshReverb(ctx, log, cur); err != nil {
			return err
		}
	}
	if err := s.deployer.RestartDaemons(ctx, log, cur); err != nil {
		return err
	}
	s.deployer.RefreshPHP(ctx, log, cur)
	return nil
}

package web

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"skiff/internal/laravel"
	"skiff/internal/store"
)

// saveAppSettings stores a Node app's start command or a static site's output
// folder, and applies it right away if the site is deployed.
func (s *Server) saveAppSettings(w http.ResponseWriter, r *http.Request, _ store.Session) {
	site, ok := s.siteFromPath(w, r)
	if !ok {
		return
	}
	start := strings.TrimSpace(r.FormValue("start_command"))
	out := strings.Trim(strings.TrimSpace(r.FormValue("output_dir")), "/")
	back := s.processesURL(site) + "#app"
	if site.IsStatic() {
		back = s.siteURL(site) + "/settings#app"
	}
	fail := func(msg string) {
		setFlash(w, "err", msg)
		redirect(w, r, back)
	}
	switch {
	case site.HasApp() && !laravel.ValidStartCommand(start):
		fail("Enter the command that starts your app, e.g. npm run start.")
		return
	case site.IsStatic() && !laravel.ValidOutputDir(out):
		fail("Enter the folder your build writes to, e.g. dist (or . for the repository root).")
		return
	case site.IsLaravel():
		fail("Laravel sites don't have app settings.")
		return
	}
	if site.HasApp() {
		out = site.OutputDir
	} else {
		start = site.StartCommand
	}
	if err := s.st.SetAppSettings(site.ID, start, out); err != nil {
		s.serverError(w, err)
		return
	}
	if site.DeployedAt == nil {
		setFlash(w, "ok", "Saved. It's used on the first deploy.")
		redirect(w, r, back)
		return
	}
	s.enqueueSiteJob(w, r, site, "app", "Apply app settings for "+site.Domain, func(ctx context.Context, log io.Writer, cur store.Site) error {
		return s.deployer.ApplyAppSettings(ctx, log, cur)
	})
}

// saveWorkers stores a Laravel (or Laravel Rust) site's queue workers and scheduler and applies them.
func (s *Server) saveWorkers(w http.ResponseWriter, r *http.Request, _ store.Session) {
	site, ok := s.siteFromPath(w, r)
	if !ok {
		return
	}
	count, err := strconv.Atoi(strings.TrimSpace(r.FormValue("workers")))
	opts := strings.Join(strings.Fields(r.FormValue("options")), " ")
	scheduler := r.FormValue("scheduler") == "1"
	fail := func(msg string) {
		setFlash(w, "err", msg)
		redirect(w, r, s.processesURL(site)+"#workers")
	}
	switch {
	case !site.HasQueue():
		fail("Queue workers and the scheduler are for Laravel and Laravel Rust sites.")
		return
	case err != nil || count < 0 || count > laravel.MaxWorkers:
		fail("Choose between 0 and " + strconv.Itoa(laravel.MaxWorkers) + " workers.")
		return
	case !laravel.ValidWorkerOptions(opts):
		fail("Worker options may contain letters, digits, spaces and = , . : / - _ only.")
		return
	}
	if err := s.st.SetWorkers(site.ID, count, opts, scheduler); err != nil {
		s.serverError(w, err)
		return
	}
	if site.DeployedAt == nil {
		setFlash(w, "ok", "Saved. Workers and the scheduler start after the first deploy.")
		redirect(w, r, s.processesURL(site)+"#workers")
		return
	}
	s.enqueueSiteJob(w, r, site, "workers", "Update queue workers for "+site.Domain, func(ctx context.Context, log io.Writer, cur store.Site) error {
		return s.deployer.ApplyLaravelProcesses(ctx, log, cur)
	})
}

// restartProcesses restarts an app (and a Laravel Rust app's queue), or a Laravel site's queue workers.
func (s *Server) restartProcesses(w http.ResponseWriter, r *http.Request, _ store.Session) {
	site, ok := s.siteFromPath(w, r)
	if !ok {
		return
	}
	if site.DeployedAt == nil {
		setFlash(w, "err", "Deploy the site first.")
		redirect(w, r, s.siteURL(site))
		return
	}
	title := "Restart " + site.Domain
	if site.IsLaravel() {
		title = "Restart queue workers for " + site.Domain
	}
	s.enqueueSiteJob(w, r, site, "restart", title, func(ctx context.Context, log io.Writer, cur store.Site) error {
		if cur.HasApp() {
			if err := s.deployer.StartApp(ctx, log, cur); err != nil {
				return err
			}
			return s.deployer.RefreshRustQueue(ctx, log, cur)
		}
		return s.deployer.ApplyLaravelProcesses(ctx, log, cur)
	})
}

// enqueueSiteJob runs fn for the site (reloaded when the job starts) and
// redirects to the job's log.
func (s *Server) enqueueSiteJob(w http.ResponseWriter, r *http.Request, site store.Site, kind, title string,
	fn func(ctx context.Context, log io.Writer, cur store.Site) error) {
	if busy, _ := s.st.HasActiveJob(site.ID); busy {
		setFlash(w, "err", "Wait for the running job to finish first.")
		redirect(w, r, backTo(r, s.siteURL(site)))
		return
	}
	siteID := site.ID
	id, err := s.runner.Enqueue(&siteID, kind, title, func(ctx context.Context, log io.Writer) error {
		cur, err := s.st.Site(siteID)
		if err != nil {
			return err
		}
		return fn(ctx, log, cur)
	}, nil)
	if err != nil {
		s.serverError(w, err)
		return
	}
	redirect(w, r, "/jobs/"+strconv.FormatInt(id, 10))
}

type logsData struct {
	Site  store.Site
	Logs  string
	Error string
}

func (s *Server) logsPage(w http.ResponseWriter, r *http.Request, sess store.Session) {
	site, ok := s.siteFromPath(w, r)
	if !ok {
		return
	}
	d := logsData{Site: site}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	logs, err := s.deployer.Logs(ctx, site)
	if err != nil {
		d.Error = "Couldn't read logs: " + err.Error()
	}
	d.Logs = logs
	s.render(w, r, "site_logs", http.StatusOK, sitePageFor(sess, site, "logs", "Logs", d))
}

// setReverb turns Laravel Reverb on or off for a deployed Laravel site. When
// turning it on changes what the front end is built with (REVERB_HOST…), a
// deploy follows so the browser connects to it.
func (s *Server) setReverb(w http.ResponseWriter, r *http.Request, _ store.Session) {
	site, ok := s.siteFromPath(w, r)
	if !ok {
		return
	}
	on := r.FormValue("on") == "1"
	switch {
	case !site.IsLaravel():
		setFlash(w, "err", "Reverb is for Laravel sites.")
		redirect(w, r, s.processesURL(site))
		return
	case site.DeployedAt == nil:
		setFlash(w, "err", "Deploy the site once before turning on Reverb.")
		redirect(w, r, s.processesURL(site))
		return
	}
	if busy, _ := s.st.HasActiveJob(site.ID); busy {
		setFlash(w, "err", "Wait for the running job to finish first.")
		redirect(w, r, s.processesURL(site))
		return
	}
	siteID := site.ID
	title := "Turn off Reverb for " + site.Domain
	if on {
		title = "Turn on Reverb for " + site.Domain
	}
	rebuild := false
	id, err := s.runner.Enqueue(&siteID, "reverb", title,
		func(ctx context.Context, log io.Writer) error {
			cur, err := s.st.Site(siteID)
			if err != nil {
				return err
			}
			if !on {
				cur.Reverb = false
				if err := s.deployer.ServeReverb(ctx, log, cur, "", ""); err != nil {
					return err
				}
				return s.st.SetSiteReverb(siteID, false)
			}
			rebuild, err = s.deployer.EnableReverb(ctx, log, cur)
			if err != nil {
				return err
			}
			if err := s.st.SetSiteReverb(siteID, true); err != nil {
				return err
			}
			if rebuild {
				fmt.Fprintln(log, "\nReverb's address in .env changed, so the site deploys next to build it into the front end.")
			}
			return nil
		},
		func(err error) {
			if err == nil && rebuild {
				if cur, gerr := s.st.Site(siteID); gerr == nil {
					_, _ = s.startDeploy(cur, "Reverb settings")
				}
			}
		})
	if err != nil {
		s.serverError(w, err)
		return
	}
	redirect(w, r, "/jobs/"+strconv.FormatInt(id, 10))
}

// setOctane turns Laravel Octane on or off for a deployed Laravel site. It's
// never turned on automatically: it changes how the app runs (it stays in
// memory between requests), so it's the site owner's choice.
func (s *Server) setOctane(w http.ResponseWriter, r *http.Request, _ store.Session) {
	site, ok := s.siteFromPath(w, r)
	if !ok {
		return
	}
	on := r.FormValue("on") == "1"
	switch {
	case !site.IsLaravel():
		setFlash(w, "err", "Octane is for Laravel sites.")
		redirect(w, r, s.processesURL(site))
		return
	case site.DeployedAt == nil:
		setFlash(w, "err", "Deploy the site once before turning on Octane.")
		redirect(w, r, s.processesURL(site))
		return
	case on && r.FormValue("confirm") != "1":
		setFlash(w, "err", "Tick the box to confirm your app is ready for Octane.")
		redirect(w, r, s.processesURL(site)+"#octane")
		return
	}
	title := "Turn off Octane for " + site.Domain
	if on {
		title = "Turn on Octane for " + site.Domain
	}
	s.enqueueSiteJob(w, r, site, "octane", title, func(ctx context.Context, log io.Writer, cur store.Site) error {
		cur.Octane = on
		if err := s.deployer.ServeOctane(ctx, log, cur); err != nil {
			if on {
				// Leave nothing half-done: PHP-FPM keeps serving.
				cur.Octane = false
				_ = s.deployer.ServeOctane(ctx, io.Discard, cur)
			}
			return err
		}
		return s.st.SetSiteOctane(cur.ID, on)
	})
}

// backTo is the page the form was sent from (same site, panel paths only),
// or fallback.
func backTo(r *http.Request, fallback string) string {
	ref, err := url.Parse(r.Referer())
	if err != nil || ref.Host != r.Host || !strings.HasPrefix(ref.Path, "/") || strings.HasPrefix(ref.Path, "//") {
		return fallback
	}
	if ref.RawQuery != "" {
		return ref.Path + "?" + ref.RawQuery
	}
	return ref.Path
}

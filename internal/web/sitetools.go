package web

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/bcrypt"

	"skiff/internal/laravel"
	"skiff/internal/store"
)

// ---- cron jobs ------------------------------------------------------------------

// saveCron adds a cron job or changes one ("original" names the one edited).
func (s *Server) saveCron(w http.ResponseWriter, r *http.Request, _ store.Session) {
	site, ok := s.siteFromPath(w, r)
	if !ok {
		return
	}
	back := s.processesURL(site) + "#crons"
	fail := func(msg string) {
		setFlash(w, "err", msg)
		redirect(w, r, back)
	}
	c := store.Cron{
		Name:     strings.ToLower(strings.TrimSpace(r.FormValue("name"))),
		Schedule: strings.Join(strings.Fields(r.FormValue("schedule")), " "),
		Command:  strings.TrimSpace(r.FormValue("command")),
	}
	original := strings.TrimSpace(r.FormValue("original"))
	next := slices.Clone(site.Crons)
	at := slices.IndexFunc(next, func(x store.Cron) bool { return x.Name == original })
	if !laravel.ValidCronName(c.Name) {
		fail("Name the job with lowercase letters, digits and dashes, like sitemap or clean-tmp.")
		return
	}
	if _, err := laravel.CronCalendar(c.Schedule); err != nil {
		fail("That schedule doesn't work: " + err.Error() + ".")
		return
	}
	switch {
	case !laravel.ValidStartCommand(c.Command):
		fail("Enter the command to run, on one line.")
		return
	case original != "" && at < 0:
		fail("That cron job doesn't exist any more.")
		return
	case original == "" && len(next) >= laravel.MaxCrons:
		fail(fmt.Sprintf("A site can have up to %d cron jobs.", laravel.MaxCrons))
		return
	}
	for i, x := range next {
		if x.Name == c.Name && i != at {
			fail("There's already a cron job called " + c.Name + ".")
			return
		}
	}
	if at >= 0 {
		next[at] = c
	} else {
		next = append(next, c)
	}
	if err := s.st.SetSiteCrons(site.ID, next); err != nil {
		s.serverError(w, err)
		return
	}
	if site.DeployedAt == nil {
		setFlash(w, "ok", "Saved. "+c.Name+" starts running after the first deploy.")
		redirect(w, r, back)
		return
	}
	s.enqueueSiteJob(w, r, site, "crons", "Schedule "+c.Name+" for "+site.Domain, func(ctx context.Context, log io.Writer, cur store.Site) error {
		return s.deployer.ApplyCrons(ctx, log, cur)
	})
}

// cronAction removes a cron job, or runs it now.
func (s *Server) cronAction(w http.ResponseWriter, r *http.Request, _ store.Session) {
	site, ok := s.siteFromPath(w, r)
	if !ok {
		return
	}
	back := s.processesURL(site) + "#crons"
	name := r.FormValue("cron")
	if !slices.ContainsFunc(site.Crons, func(c store.Cron) bool { return c.Name == name }) {
		setFlash(w, "err", "That cron job doesn't exist any more.")
		redirect(w, r, back)
		return
	}
	switch r.PathValue("action") {
	case "delete":
		next := slices.DeleteFunc(slices.Clone(site.Crons), func(c store.Cron) bool { return c.Name == name })
		if err := s.st.SetSiteCrons(site.ID, next); err != nil {
			s.serverError(w, err)
			return
		}
		if site.DeployedAt == nil {
			setFlash(w, "ok", "Removed "+name+".")
			redirect(w, r, back)
			return
		}
		s.enqueueSiteJob(w, r, site, "crons", "Remove cron job "+name+" from "+site.Domain, func(ctx context.Context, log io.Writer, cur store.Site) error {
			return s.deployer.ApplyCrons(ctx, log, cur)
		})
	case "run":
		if site.DeployedAt == nil {
			setFlash(w, "err", "Deploy the site first.")
			redirect(w, r, back)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
		defer cancel()
		var out strings.Builder
		if err := s.deployer.RunCron(ctx, &out, site, name); err != nil {
			setFlash(w, "err", "Couldn't start "+name+": "+strings.TrimSpace(out.String()+" "+err.Error()))
		} else {
			setFlash(w, "ok", "Started "+name+". Its output goes to Logs; this page shows how it went.")
		}
		redirect(w, r, back)
	default:
		http.NotFound(w, r)
	}
}

// ---- password protection ----------------------------------------------------------

// setProtect asks for a password on the site, changes it, or makes the site
// public again.
func (s *Server) setProtect(w http.ResponseWriter, r *http.Request, _ store.Session) {
	site, ok := s.siteFromPath(w, r)
	if !ok {
		return
	}
	back := s.siteURL(site) + "/settings#protect"
	fail := func(msg string) {
		setFlash(w, "err", msg)
		redirect(w, r, back)
	}
	var p *store.Protect
	title := "Make " + site.Domain + " public"
	if r.FormValue("on") == "1" {
		user := strings.TrimSpace(r.FormValue("username"))
		pw := r.FormValue("password")
		ips, err := laravel.ParseAllowIPs(r.FormValue("ips"))
		switch {
		case !laravel.ValidProtectUser(user):
			fail("Choose a username: letters, digits and . _ @ - only.")
			return
		case err != nil:
			fail(strings.ToUpper(err.Error()[:1]) + err.Error()[1:] + ".")
			return
		case pw == "" && (site.Protect == nil || site.Protect.Username != user):
			fail("Choose a password.")
			return
		case pw != "" && len(pw) < 8:
			fail("Use a password of at least 8 characters.")
			return
		case len(pw) > 72:
			fail("Use a password of at most 72 characters.")
			return
		}
		p = &store.Protect{Username: user, AllowIPs: ips}
		if pw == "" {
			p.Hash = site.Protect.Hash
		} else {
			h, err := bcrypt.GenerateFromPassword([]byte(pw), bcrypt.DefaultCost)
			if err != nil {
				s.serverError(w, err)
				return
			}
			p.Hash = string(h)
		}
		title = "Ask for a password on " + site.Domain
	}
	if err := s.st.SetSiteProtect(site.ID, p); err != nil {
		s.serverError(w, err)
		return
	}
	if site.DeployedAt == nil {
		setFlash(w, "ok", "Saved. It applies from the first deploy.")
		redirect(w, r, back)
		return
	}
	s.enqueueSiteJob(w, r, site, "protect", title, func(ctx context.Context, log io.Writer, cur store.Site) error {
		return s.deployer.ApplyProtect(ctx, log, cur)
	})
}

// ---- .env history -----------------------------------------------------------------

// envChange is how one version of a .env differs from the one before.
type envChange struct {
	Added, Removed, Changed []string
}

func (c envChange) Empty() bool { return len(c.Added)+len(c.Removed)+len(c.Changed) == 0 }

func envKeys(content string) map[string]string {
	m := map[string]string{}
	for _, line := range strings.Split(content, "\n") {
		line = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "export "))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if k, v, ok := strings.Cut(line, "="); ok {
			m[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}
	return m
}

func diffEnv(before, after string) envChange {
	a, b := envKeys(before), envKeys(after)
	var c envChange
	for k, v := range b {
		old, ok := a[k]
		switch {
		case !ok:
			c.Added = append(c.Added, k)
		case old != v:
			c.Changed = append(c.Changed, k)
		}
	}
	for k := range a {
		if _, ok := b[k]; !ok {
			c.Removed = append(c.Removed, k)
		}
	}
	sort.Strings(c.Added)
	sort.Strings(c.Removed)
	sort.Strings(c.Changed)
	return c
}

// recordEnv keeps a version of the site's .env if it changed since the last
// one Skiff saw (also when it was changed by Skiff itself or on the server).
func (s *Server) recordEnv(site store.Site, content, note string) {
	if strings.TrimSpace(content) == "" {
		return
	}
	_, _ = s.st.AddEnvVersion(site.ID, content, note)
}

type envVersionRow struct {
	store.EnvVersion
	Change envChange
	First  bool // the oldest version kept
	Live   bool // what the server has now
}

type envHistoryData struct {
	Site     store.Site
	Versions []envVersionRow
	Kept     int
	Error    string
}

func (s *Server) envHistoryPage(w http.ResponseWriter, r *http.Request, sess store.Session) {
	site, ok := s.siteFromPath(w, r)
	if !ok {
		return
	}
	d := envHistoryData{Site: site, Kept: store.EnvVersionsKept}
	if !s.cfg.DryRun {
		ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
		live, err := s.deployer.ReadEnv(ctx, site)
		cancel()
		if err != nil {
			d.Error = "Couldn't read .env: " + err.Error()
		} else {
			s.recordEnv(site, live, "Changed outside the editor")
		}
	}
	versions, err := s.st.EnvVersions(site.ID, store.EnvVersionsKept)
	if err != nil {
		s.serverError(w, err)
		return
	}
	for i, v := range versions {
		row := envVersionRow{EnvVersion: v, Live: i == 0}
		if i+1 < len(versions) {
			row.Change = diffEnv(versions[i+1].Content, v.Content)
		} else {
			row.First = true
		}
		d.Versions = append(d.Versions, row)
	}
	s.render(w, r, "site_env_history", http.StatusOK, sitePageFor(sess, site, "env", "Env history", d))
}

// restoreEnv writes an earlier version of the .env back.
func (s *Server) restoreEnv(w http.ResponseWriter, r *http.Request, _ store.Session) {
	site, ok := s.siteFromPath(w, r)
	if !ok {
		return
	}
	id, _ := strconv.ParseInt(r.FormValue("version"), 10, 64)
	v, err := s.st.EnvVersion(site.ID, id)
	if err != nil {
		setFlash(w, "err", "That version isn't kept any more.")
		redirect(w, r, s.siteURL(site)+"/env/history")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	if live, err := s.deployer.ReadEnv(ctx, site); err == nil {
		s.recordEnv(site, live, "Changed outside the editor")
	}
	if err := s.deployer.WriteEnv(ctx, site, v.Content); err != nil {
		setFlash(w, "err", "Couldn't restore .env: "+err.Error())
		redirect(w, r, s.siteURL(site)+"/env/history")
		return
	}
	s.recordEnv(site, v.Content, "Restored the version from "+v.CreatedAt.Format("Jan 2, 15:04"))
	s.afterEnvChange(w, r, site, "Restored the version from "+v.CreatedAt.Format("Jan 2, 15:04")+".", s.siteURL(site)+"/env/history")
}

// afterEnvChange restarts what reads the environment when it starts, or
// just confirms.
func (s *Server) afterEnvChange(w http.ResponseWriter, r *http.Request, site store.Site, msg, back string) {
	if site.DeployedAt != nil && (site.HasApp() || site.WorkerCount > 0 || site.Scheduler || site.Reverb || site.Octane || len(site.Daemons) > 0 || laravelPHPFrozen(site)) {
		setFlash(w, "ok", msg+" Restarting so it takes effect.")
		s.enqueueSiteJob(w, r, site, "restart", "Restart "+site.Domain+" after .env change",
			func(ctx context.Context, log io.Writer, cur store.Site) error {
				return s.restartForEnv(ctx, log, cur)
			})
		return
	}
	setFlash(w, "ok", msg)
	redirect(w, r, back)
}

// Package web is Skiff's HTTP panel: server-rendered pages, no build step.
package web

import (
	"bytes"
	"context"
	"crypto/rand"
	"embed"
	"encoding/hex"
	"fmt"
	"html/template"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"skiff/internal/executor"
	"skiff/internal/github"
	"skiff/internal/jobs"
	"skiff/internal/laravel"
	"skiff/internal/store"
)

//go:embed templates static
var assets embed.FS

// Setting keys.
const (
	keyProvisioned  = "server_provisioned"
	keyClientID     = "github_client_id"
	keyClientSecret = "github_client_secret"
	keyGitHubToken  = "github_token"
	keyGitHubLogin  = "github_login"
	keyACMEEmail    = "letsencrypt_email"
	keyPanelDomain  = "panel_domain"   // set once the panel has a working HTTPS domain
	keyProxySecret  = "proxy_secret"   // sent by the panel's Nginx proxy (see clientIP)
	keyPHPWorkers   = "php_workers"    // PHP-FPM processes per PHP version (Server page)
	keyMySQLMB      = "mysql_mb"       // MySQL's buffer pool in MB (Server page)
	keyOPcache      = "opcache_frozen" // "1": OPcache doesn't check files (Server page)
)

type Config struct {
	Store      *store.Store
	Runner     *jobs.Runner
	Exec       executor.Executor
	DataDir    string
	ListenAddr string // e.g. ":8090"; its port is what the Nginx proxy targets
	BaseURL    string // public URL of the panel; "" derives it from each request
	DryRun     bool
	Version    string

	// ManageNginx lets the panel fix up this machine's Nginx when it starts
	// (adding the catch-all server). Only "skiff serve" sets it, so tests and
	// tools never touch the Nginx of the machine they happen to run on.
	ManageNginx bool

	ACMEServer   string // optional ACME directory URL (e.g. Let's Encrypt staging)
	ACMEInsecure bool   // skip TLS verification of ACMEServer (local test servers only)

	// Context stops background work (scheduled backups, health sampling).
	Context context.Context
}

type Server struct {
	cfg      Config
	st       *store.Store
	runner   *jobs.Runner
	deployer *laravel.Deployer
	mux      *http.ServeMux
	pages    map[string]*template.Template
	limiter  *limiter

	setupMu    sync.Mutex
	setupToken string

	proxySecret string // the panel proxy's X-Skiff-Proxy value
	twofa       *twoFA

	repoMu    sync.Mutex
	repoToken string
	repoAt    time.Time
	repoList  []github.Repo

	healthMu   sync.Mutex
	healthNow  *laravel.Health // latest sample
	healthHist []healthSample  // last 24 hours, one a minute

	panelMu     sync.Mutex
	cloudflare  cloudflareCache
	panelDomain string    // cached keyPanelDomain
	panelAt     time.Time // when panelDomain was read
	panelLink   string    // where to continue after the panel moves to HTTPS

	notes notifyState
	ovc   overviewCache
}

// panelHTTPSDomain returns the panel's HTTPS domain, or "". It is cached for a
// few seconds so the CLI ("skiff reset-panel-domain") takes effect without a restart.
func (s *Server) panelHTTPSDomain() string {
	s.panelMu.Lock()
	defer s.panelMu.Unlock()
	if time.Since(s.panelAt) > 5*time.Second {
		s.panelDomain, _ = s.st.Setting(keyPanelDomain)
		s.panelAt = time.Now()
	}
	return s.panelDomain
}

func (s *Server) setPanelHTTPSDomain(domain string) error {
	var err error
	if domain == "" {
		err = s.st.DeleteSettings(keyPanelDomain)
	} else {
		err = s.st.SetSetting(keyPanelDomain, domain)
	}
	s.panelMu.Lock()
	s.panelAt = time.Time{} // force a re-read
	s.panelMu.Unlock()
	return err
}

func (s *Server) panelPort() string {
	_, port, err := net.SplitHostPort(s.cfg.ListenAddr)
	if err != nil || port == "" {
		return "8090"
	}
	return port
}

// isLoopback reports whether the request reached the panel from this machine:
// through the Nginx proxy, or an SSH tunnel.
func isLoopback(r *http.Request) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func New(cfg Config) (*Server, error) {
	s := &Server{
		cfg:      cfg,
		st:       cfg.Store,
		runner:   cfg.Runner,
		deployer: &laravel.Deployer{Exec: cfg.Exec, ACMEServer: cfg.ACMEServer, ACMEInsecure: cfg.ACMEInsecure},
		limiter:  newLimiter(),
		twofa:    newTwoFA(),
	}
	s.runner.SetOnDone(s.jobFinished)
	if err := s.loadTemplates(); err != nil {
		return nil, err
	}
	s.needsSetup() // prints the setup token on first start
	if err := s.loadProxySecret(); err != nil {
		return nil, err
	}
	// Servers set up before the catch-all existed get it, so a site's domain
	// opened over HTTPS before it has a certificate can't land on the panel.
	if s.cfg.ManageNginx && !s.cfg.DryRun && laravel.NeedsGzip() {
		if _, err := s.runner.Enqueue(nil, "nginx-gzip", "Compress text responses",
			func(ctx context.Context, log io.Writer) error {
				return s.deployer.EnsureGzip(ctx, log)
			}, nil); err != nil {
			slog.Error("queue nginx gzip", "err", err)
		}
	}
	// PHP versions installed from now on get the pool size set on the Server
	// page (or one worked out from the RAM).
	if v, _ := s.st.Setting(keyPHPWorkers); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			laravel.SetPHPWorkers(n)
		}
	}
	if v, _ := s.st.Setting(keyOPcache); v == "1" {
		laravel.SetOPcacheFrozen(true)
	}
	if s.cfg.ManageNginx && !s.cfg.DryRun && laravel.NeedsCatchAll() {
		if _, err := s.runner.Enqueue(nil, "nginx-catch-all", "Turn away unknown domains",
			func(ctx context.Context, log io.Writer) error {
				return s.deployer.EnsureCatchAll(ctx, log)
			}, nil); err != nil {
			slog.Error("queue nginx catch-all", "err", err)
		}
	}
	// Sites still on an untouched older default deploy script get the current one.
	if n, err := s.st.UpgradeDeployScripts(laravel.PreviousDefaultDeployScripts, laravel.DefaultDeployScript); err != nil {
		slog.Error("upgrade deploy scripts", "err", err)
	} else if n > 0 {
		slog.Info("upgraded sites to the new default deploy script", "sites", n)
	}
	s.routes()
	ctx := cfg.Context
	if ctx == nil {
		ctx = context.Background()
	}
	go s.backupLoop(ctx)
	go s.healthLoop(ctx)
	return s, nil
}

func (s *Server) routes() {
	m := http.NewServeMux()
	static, _ := fs.Sub(assets, "static")
	// The asset URLs carry the version (?v=), so an update loads the new
	// script even through a CDN; no-cache makes browsers and proxies check
	// back rather than keep an old copy.
	files := http.StripPrefix("/static/", http.FileServer(http.FS(static)))
	m.Handle("GET /static/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-cache")
		files.ServeHTTP(w, r)
	}))

	m.HandleFunc("GET /setup", s.setupPage)
	m.HandleFunc("POST /setup", s.setupSubmit)
	m.HandleFunc("GET /login", s.loginPage)
	m.HandleFunc("POST /login", s.loginSubmit)
	m.HandleFunc("GET /login/2fa", s.login2FAPage)
	m.HandleFunc("POST /login/2fa", s.login2FASubmit)
	m.HandleFunc("POST /logout", s.auth(s.logout))

	m.HandleFunc("GET /{$}", s.auth(s.dashboard))
	m.HandleFunc("POST /server/provision", s.auth(s.provision))
	m.HandleFunc("POST /checklist/hide", s.auth(s.hideChecklist))
	m.HandleFunc("GET /repos", s.auth(s.reposPage))

	m.HandleFunc("GET /sites/new", s.auth(s.newSitePage))
	m.HandleFunc("GET /sites/detect", s.auth(s.detectFramework))
	m.HandleFunc("POST /sites", s.auth(s.createSite))
	m.HandleFunc("GET /sites/{id}", s.auth(s.sitePage))
	m.HandleFunc("GET /sites/{id}/deployments", s.auth(s.siteDeploymentsPage))
	m.HandleFunc("GET /sites/{id}/settings", s.auth(s.siteSettingsPage))
	m.HandleFunc("GET /sites/{id}/environments", s.auth(s.environmentsPage))
	m.HandleFunc("POST /sites/{id}/environments", s.auth(s.createEnvironment))
	m.HandleFunc("POST /sites/{id}/promote", s.auth(s.promote))
	m.HandleFunc("POST /sites/{id}/deploy", s.auth(s.deploySite))
	m.HandleFunc("POST /sites/{id}/rollback", s.auth(s.rollback))
	m.HandleFunc("POST /sites/{id}/app", s.auth(s.saveAppSettings))
	m.HandleFunc("POST /sites/{id}/workers", s.auth(s.saveWorkers))
	m.HandleFunc("POST /sites/{id}/restart", s.auth(s.restartProcesses))
	m.HandleFunc("GET /sites/{id}/logs", s.auth(s.logsPage))
	m.HandleFunc("POST /sites/{id}/script", s.auth(s.saveScript))
	m.HandleFunc("POST /sites/{id}/php", s.auth(s.setPHP))
	m.HandleFunc("POST /sites/{id}/node", s.auth(s.setNode))
	m.HandleFunc("POST /sites/{id}/python", s.auth(s.setPython))
	m.HandleFunc("POST /sites/{id}/redis", s.auth(s.useRedis))
	m.HandleFunc("POST /sites/{id}/autodeploy", s.auth(s.enableAutoDeploy))
	m.HandleFunc("POST /sites/{id}/autodeploy/disable", s.auth(s.disableAutoDeploy))

	// Public: GitHub can't log in, so these are authenticated by HMAC signature.
	m.HandleFunc("POST /hooks/github/{id}", s.githubWebhook)
	m.HandleFunc("GET /sites/{id}/env", s.auth(s.envPage))
	m.HandleFunc("POST /sites/{id}/env", s.auth(s.saveEnv))
	m.HandleFunc("POST /sites/{id}/delete", s.auth(s.deleteSite))
	m.HandleFunc("GET /sites/{id}/commands", s.auth(s.commandsPage))
	m.HandleFunc("POST /sites/{id}/commands", s.auth(s.runCommand))
	m.HandleFunc("POST /sites/{id}/https", s.auth(s.enableHTTPS))
	m.HandleFunc("POST /sites/{id}/https/disable", s.auth(s.disableHTTPS))
	m.HandleFunc("POST /sites/{id}/domain", s.auth(s.changeDomain))
	m.HandleFunc("POST /sites/{id}/reverb", s.auth(s.setReverb))
	m.HandleFunc("POST /sites/{id}/octane", s.auth(s.setOctane))
	m.HandleFunc("GET /sites/{id}/domains", s.auth(s.siteDomainsPage))
	m.HandleFunc("GET /sites/{id}/icon", s.auth(s.siteIconHandler))
	m.HandleFunc("POST /sites/{id}/aliases", s.auth(s.addAlias))
	m.HandleFunc("POST /sites/{id}/aliases/{action}", s.auth(s.aliasAction))
	m.HandleFunc("POST /sites/{id}/certificate", s.auth(s.renewCert))
	m.HandleFunc("GET /sites/{id}/processes", s.auth(s.siteProcessesPage))
	m.HandleFunc("POST /sites/{id}/daemons", s.auth(s.saveDaemon))
	m.HandleFunc("POST /sites/{id}/daemons/{action}", s.auth(s.daemonAction))
	m.HandleFunc("POST /sites/{id}/maintenance", s.auth(s.setMaintenance))
	m.HandleFunc("POST /sites/{id}/search", s.auth(s.useSearch))
	m.HandleFunc("POST /sites/{id}/crons", s.auth(s.saveCron))
	m.HandleFunc("POST /sites/{id}/crons/{action}", s.auth(s.cronAction))
	m.HandleFunc("POST /sites/{id}/protect", s.auth(s.setProtect))
	m.HandleFunc("GET /sites/{id}/env/history", s.auth(s.envHistoryPage))
	m.HandleFunc("POST /sites/{id}/env/restore", s.auth(s.restoreEnv))
	m.HandleFunc("GET /sites/{id}/speed", s.auth(s.siteSpeedPage))
	m.HandleFunc("POST /sites/{id}/speed/test", s.auth(s.speedTest))
	m.HandleFunc("POST /sites/{id}/speed/logging", s.auth(s.speedLogging))
	m.HandleFunc("POST /sites/{id}/previews", s.auth(s.setPreviews))

	m.HandleFunc("GET /databases", s.auth(s.databasesPage))
	m.HandleFunc("GET /databases/browse", s.auth(s.browserPage))
	m.HandleFunc("POST /databases/browse", s.auth(s.browserPage))
	m.HandleFunc("GET /databases/browse/export", s.auth(s.exportTable))
	m.HandleFunc("POST /databases", s.auth(s.createDatabase))
	m.HandleFunc("POST /services/{service}/install", s.auth(s.installService))
	m.HandleFunc("POST /databases/{id}/retry", s.auth(s.retryDatabase))
	m.HandleFunc("POST /databases/{id}/attach", s.auth(s.attachDatabase))
	m.HandleFunc("POST /databases/{id}/detach", s.auth(s.detachDatabase))
	m.HandleFunc("POST /databases/{id}/delete", s.auth(s.deleteDatabase))

	m.HandleFunc("GET /jobs/{id}", s.auth(s.jobPage))
	m.HandleFunc("GET /jobs/{id}/log", s.auth(s.jobLog))

	m.HandleFunc("GET /server", s.auth(s.serverPage))
	m.HandleFunc("POST /server/tuning", s.auth(s.saveTuning))
	m.HandleFunc("GET /security", s.auth(s.securityPage))
	m.HandleFunc("POST /security/firewall", s.auth(s.setFirewall))
	m.HandleFunc("POST /security/fail2ban", s.auth(s.setFail2ban))
	m.HandleFunc("POST /security/unban", s.auth(s.unban))
	m.HandleFunc("POST /security/updates", s.auth(s.setAutoUpdates))
	m.HandleFunc("GET /notifications", s.auth(s.notificationsPage))
	m.HandleFunc("POST /notifications", s.auth(s.saveNotifications))
	m.HandleFunc("GET /backups", s.auth(s.backupsPage))
	m.HandleFunc("POST /backups/run", s.auth(s.runBackupNow))
	m.HandleFunc("POST /backups/settings", s.auth(s.saveBackupSettings))
	m.HandleFunc("POST /backups/storage", s.auth(s.saveBackupStorage))
	m.HandleFunc("POST /backups/storage/remove", s.auth(s.removeBackupStorage))
	m.HandleFunc("POST /backups/{id}/restore", s.auth(s.restoreBackup))
	m.HandleFunc("GET /backups/import", s.auth(s.importPage))
	m.HandleFunc("POST /backups/import", s.auth(s.startImport))
	m.HandleFunc("POST "+uploadRoute, s.auth(s.uploadChunk))
	m.HandleFunc("POST /backups/{id}/delete", s.auth(s.deleteBackupHandler))
	m.HandleFunc("GET /backups/{id}/download", s.auth(s.downloadBackup))

	m.HandleFunc("GET /settings", s.auth(s.settingsPage))
	m.HandleFunc("POST /settings/github", s.auth(s.saveGitHubApp))
	m.HandleFunc("POST /settings/2fa/start", s.auth(s.start2FA))
	m.HandleFunc("POST /settings/2fa/enable", s.auth(s.enable2FA))
	m.HandleFunc("POST /settings/2fa/disable", s.auth(s.disable2FA))
	m.HandleFunc("POST /settings/sessions/revoke", s.auth(s.revokeSessions))
	m.HandleFunc("POST /settings/panel", s.auth(s.enablePanelHTTPS))
	m.HandleFunc("POST /settings/panel/disable", s.auth(s.disablePanelHTTPS))
	m.HandleFunc("GET /github/connect", s.auth(s.githubConnect))
	m.HandleFunc("GET /github/callback", s.auth(s.githubCallback))
	m.HandleFunc("POST /github/disconnect", s.auth(s.githubDisconnect))
	s.mux = m
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("X-Frame-Options", "DENY")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "same-origin")
	h.Set("Content-Security-Policy", "default-src 'self'; img-src 'self' data:; form-action 'self'; frame-ancestors 'none'")
	// Once the panel has an HTTPS domain, plain-HTTP visits from outside are
	// sent there, so credentials never cross the network unencrypted. Local
	// requests (the Nginx proxy, SSH tunnels) are served as usual. 307, not
	// 308: browsers cache permanent redirects, which would break the IP
	// address if the domain is later removed.
	if s.cfg.BaseURL == "" && !isLoopback(r) {
		if domain := s.panelHTTPSDomain(); domain != "" {
			http.Redirect(w, r, "https://"+domain+r.URL.RequestURI(), http.StatusTemporaryRedirect)
			return
		}
		// Until then the panel's own port speaks HTTPS (self-signed); plain
		// HTTP is for local clients only (SSH tunnels, Skiff's Nginx proxy).
		if r.TLS == nil {
			http.Redirect(w, r, "https://"+r.Host+r.URL.RequestURI(), http.StatusTemporaryRedirect)
			return
		}
	}
	// Forms are small. Upload chunks have their own, larger limit, applied
	// once the request is known to come from a logged-in admin.
	if r.Method == http.MethodPost && r.URL.Path != uploadRoute {
		r.Body = http.MaxBytesReader(w, r.Body, 2<<20)
	}
	s.mux.ServeHTTP(w, r)
}

// ---- first-run setup -------------------------------------------------------

func (s *Server) setupTokenPath() string { return filepath.Join(s.cfg.DataDir, "setup-token") }

// needsSetup reports whether no admin exists yet, creating a one-time setup
// token if needed. The token stops a stranger who finds the fresh panel first
// from claiming it.
func (s *Server) needsSetup() bool {
	s.setupMu.Lock()
	defer s.setupMu.Unlock()
	if s.setupToken != "" {
		// Follow the file in case "skiff reset-admin" replaced the token.
		if b, err := os.ReadFile(s.setupTokenPath()); err == nil && len(strings.TrimSpace(string(b))) >= 16 {
			s.setupToken = strings.TrimSpace(string(b))
		}
		return true
	}
	n, err := s.st.UserCount()
	if err != nil || n > 0 {
		return false
	}
	// Reuse a token already on disk (e.g. written by "skiff reset-admin").
	if b, err := os.ReadFile(s.setupTokenPath()); err == nil && len(strings.TrimSpace(string(b))) >= 16 {
		s.setupToken = strings.TrimSpace(string(b))
	} else {
		s.setupToken = randomHex(16)
		if err := os.WriteFile(s.setupTokenPath(), []byte(s.setupToken+"\n"), 0o600); err != nil {
			slog.Error("write setup token", "err", err)
		}
	}
	slog.Info("no admin account yet: open /setup?token="+s.setupToken+" to create one", "token_file", s.setupTokenPath())
	return true
}

// ---- rendering -------------------------------------------------------------

type flash struct{ Kind, Msg string }

type page struct {
	Host  string // the panel's host name, shown in the header
	Title string
	Nav   string // global section: sites, repos, databases, settings
	// Site pages switch the sidebar to the site's own navigation.
	Site    *store.Site
	Envs    []store.Site // the site's environments, production first
	SiteNav string       // overview, deployments, environments, env, commands, logs, settings
	Crumb   string       // last breadcrumb on site pages ("" on the overview)
	User    string
	CSRF    string
	Flash   flash
	DryRun  bool
	Version string
	Data    any

	Running     *store.Job   // a job in progress anywhere, for the top bar
	SiteJob     *store.Job   // on site pages: the site's job in progress
	AllSites    []store.Site // for the "Go to" palette
	SiteID      int64        // the current site's id, or 0
	Palette     []paletteItem
	Theme       string // data-theme on <html>: "light", "dark", or "" to follow the system
	ThemeChoice string // what's picked in the account menu: "dark" (the default), "light" or "system"
}

func (s *Server) loadTemplates() error {
	funcs := template.FuncMap{
		"ago":         ago,
		"initial":     initial,
		"statusLabel": func(s string) string { return statusOf(s).label },
		"statusTone":  func(s string) string { return statusOf(s).tone },
		"statusPulse": func(s string) bool { return statusOf(s).pulse },
		"bytes":       humanBytes,
		"engineLabel": engineLabel,
		"sub64":       func(a, b int64) int64 { return a - b },
		"duration":    humanDuration,
		"ms":          humanMs,
		"add":         func(a, b int) int { return a + b },
		"sub":         func(a, b int) int { return a - b },
		"maxRows":     func() int { return laravel.MaxResultRows },
		"pct": func(a, b int) int {
			if b == 0 {
				return 0
			}
			return a * 100 / b
		},
		"revHash":    func(rev string) string { h, _, _ := strings.Cut(rev, " "); return h },
		"revSubject": func(rev string) string { _, sub, _ := strings.Cut(rev, " "); return sub },
		"now":        time.Now,
		// cronCal is a cron schedule in systemd's words ("" if invalid).
		"cronCal": func(s string) string { c, _ := laravel.CronCalendar(s); return c },
		"until": func(t time.Time) string {
			if t.IsZero() {
				return ""
			}
			d := time.Until(t).Round(time.Minute)
			switch {
			case d < time.Minute:
				return "in under a minute"
			case d < time.Hour:
				return fmt.Sprintf("in %d min", int(d.Minutes()))
			case d < 48*time.Hour:
				return fmt.Sprintf("in %d h %d min", int(d.Hours()), int(d.Minutes())%60)
			}
			return t.Format("Jan 2, 15:04")
		},
		// backupStatus maps a backup's status onto the job status styles.
		"backupStatus": func(s string) string {
			switch s {
			case store.BackupOK:
				return store.JobSuccess
			case store.BackupRunning:
				return store.JobRunning
			}
			return store.JobFailed
		},
		"backupReason": func(r string) string {
			switch r {
			case store.BackupScheduled:
				return "Nightly"
			case store.BackupDeploy:
				return "Before deploy"
			case store.BackupRestore:
				return "Before restore"
			case store.BackupImport:
				return "Imported"
			}
			return "Manual"
		},
		// dict builds a map for passing several values to a partial.
		"dict": func(kv ...any) map[string]any {
			m := make(map[string]any, len(kv)/2)
			for i := 0; i+1 < len(kv); i += 2 {
				if k, ok := kv[i].(string); ok {
					m[k] = kv[i+1]
				}
			}
			return m
		},
	}
	s.pages = map[string]*template.Template{}
	names, err := fs.Glob(assets, "templates/*.html")
	if err != nil {
		return err
	}
	for _, n := range names {
		name := strings.TrimSuffix(filepath.Base(n), ".html")
		if name == "layout" {
			continue
		}
		t, err := template.New(name).Funcs(funcs).ParseFS(assets, "templates/layout.html", n)
		if err != nil {
			return fmt.Errorf("template %s: %w", name, err)
		}
		s.pages[name] = t
	}
	return nil
}

func pageFor(sess store.Session, title, nav string, data any) page {
	return page{Title: title, Nav: nav, User: sess.Username, CSRF: sess.CSRF, Data: data}
}

// sitePageFor builds a page that belongs to one site: the sidebar shows the
// site's sections and the top bar its breadcrumbs.
func sitePageFor(sess store.Session, site store.Site, nav, crumb string, data any) page {
	title := site.Domain
	if crumb != "" {
		title += " · " + crumb
	}
	p := pageFor(sess, title, "sites", data)
	p.Site, p.SiteNav, p.Crumb = &site, nav, crumb
	return p
}

func (s *Server) render(w http.ResponseWriter, r *http.Request, name string, status int, p page) {
	if c, err := r.Cookie("skiff_flash"); err == nil {
		if v, err := url.QueryUnescape(c.Value); err == nil && p.Flash.Msg == "" {
			kind, msg, _ := strings.Cut(v, ":")
			p.Flash = flash{Kind: kind, Msg: msg}
		}
		http.SetCookie(w, &http.Cookie{Name: "skiff_flash", Path: "/", MaxAge: -1})
	}
	p.DryRun = s.cfg.DryRun
	// The theme picked in the account menu (app.js sets the cookie), so the
	// page arrives in it without a flash.
	// Dark unless Light or System was picked.
	p.Theme, p.ThemeChoice = "dark", "dark"
	if c, err := r.Cookie("skiff_theme"); err == nil {
		switch c.Value {
		case "light":
			p.Theme, p.ThemeChoice = "light", "light"
		case "system":
			p.Theme, p.ThemeChoice = "", "system"
		}
	}
	p.Host = r.Host
	if h, _, err := net.SplitHostPort(r.Host); err == nil {
		p.Host = h
	}
	p.Version = s.cfg.Version
	if p.Site != nil {
		p.Envs, _ = s.st.Environments(*p.Site)
		p.SiteID = p.Site.ID
	}
	if p.User != "" {
		p.AllSites, _ = s.st.Sites()
		if jobs, err := s.st.RecentJobs(8); err == nil {
			for i := range jobs {
				if jobs[i].Done() {
					continue
				}
				if p.Running == nil || jobs[i].Status == store.JobRunning {
					p.Running = &jobs[i]
				}
				if p.Site != nil && jobs[i].SiteID != nil && *jobs[i].SiteID == p.Site.ID {
					p.SiteJob = &jobs[i]
				}
			}
		}
		// The job page shows its own progress.
		if name == "job" {
			p.Running, p.SiteJob = nil, nil
		}
		p.Palette = s.paletteItems(p)
	}
	t, ok := s.pages[name]
	if !ok {
		http.Error(w, "unknown page "+name, http.StatusInternalServerError)
		return
	}
	var buf bytes.Buffer
	if err := t.ExecuteTemplate(&buf, "layout", p); err != nil {
		slog.Error("render", "page", name, "err", err)
		http.Error(w, "template error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = buf.WriteTo(w)
}

func setFlash(w http.ResponseWriter, kind, msg string) {
	http.SetCookie(w, &http.Cookie{
		Name: "skiff_flash", Value: url.QueryEscape(kind + ":" + msg),
		Path: "/", HttpOnly: true, SameSite: http.SameSiteLaxMode, MaxAge: 60,
	})
}

func redirect(w http.ResponseWriter, r *http.Request, to string) {
	http.Redirect(w, r, to, http.StatusSeeOther)
}

func randomHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

type statusStyle struct {
	label, tone string // tone: ok | info | warn | err | neutral
	pulse       bool
}

// statusOf maps site, job and database statuses to how they're shown.
func statusOf(s string) statusStyle {
	switch s {
	case store.SiteActive, store.DBReady:
		return statusStyle{"Ready", "ok", false}
	case store.JobSuccess:
		return statusStyle{"Succeeded", "ok", false}
	case store.SiteDeploying:
		return statusStyle{"Building", "info", true}
	case store.JobRunning:
		return statusStyle{"Running", "info", true}
	case store.JobQueued:
		return statusStyle{"Queued", "neutral", false}
	case store.DBPending:
		return statusStyle{"Pending", "neutral", false}
	case store.SiteNew:
		return statusStyle{"Not deployed", "neutral", false}
	case store.SiteDeleting:
		return statusStyle{"Deleting", "warn", true}
	case store.JobFailed:
		return statusStyle{"Failed", "err", false}
	}
	return statusStyle{s, "neutral", false}
}

// humanDuration formats an uptime like "12 days" or "3 h 20 min".
func humanDuration(d time.Duration) string {
	switch {
	case d >= 48*time.Hour:
		return fmt.Sprintf("%d days", int(d.Hours()/24))
	case d >= time.Hour:
		return fmt.Sprintf("%d h %d min", int(d.Hours()), int(d.Minutes())%60)
	}
	return fmt.Sprintf("%d min", int(d.Minutes()))
}

// humanBytes formats a size like "4.2 MB".
func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(n)/float64(div), "KMGTPE"[exp])
}

// initial returns the first letter or digit of s, for monogram avatars.
func initial(s string) string {
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			return strings.ToUpper(string(r))
		}
	}
	return "?"
}

func ago(v any) string {
	var t time.Time
	switch x := v.(type) {
	case time.Time:
		t = x
	case *time.Time:
		if x == nil {
			return "never"
		}
		t = *x
	default:
		return ""
	}
	if t.IsZero() {
		return "never"
	}
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	case d < 30*24*time.Hour:
		return fmt.Sprintf("%dd ago", int(d.Hours()/24))
	default:
		return t.Format("Jan 2, 2006")
	}
}

// baseURL is the panel's public origin, used for the GitHub callback URL.
func (s *Server) baseURL(r *http.Request) string {
	if s.cfg.BaseURL != "" {
		return strings.TrimRight(s.cfg.BaseURL, "/")
	}
	if domain := s.panelHTTPSDomain(); domain != "" {
		return "https://" + domain
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	return scheme + "://" + r.Host
}

func (s *Server) secureCookies(r *http.Request) bool {
	return r.TLS != nil || strings.HasPrefix(s.baseURL(r), "https://")
}

// loadProxySecret reads (or creates) the secret the panel's Nginx proxy sends.
// A panel proxy set up before the secret existed gets it added, so the client
// IPs it forwards stay trusted.
func (s *Server) loadProxySecret() error {
	secret, err := s.st.Setting(keyProxySecret)
	if err != nil {
		return err
	}
	if secret == "" {
		secret = randomHex(32)
		if err := s.st.SetSetting(keyProxySecret, secret); err != nil {
			return err
		}
	}
	s.proxySecret = secret
	if s.cfg.DryRun || s.panelHTTPSDomain() == "" {
		return nil
	}
	if b, err := os.ReadFile(laravel.PanelNginxConfigPath); err == nil && !strings.Contains(string(b), proxyHeader+" "+secret+";") {
		if _, err := s.runner.Enqueue(nil, "panel-proxy", "Secure the panel's proxy",
			func(ctx context.Context, log io.Writer) error {
				return s.deployer.SetPanelProxySecret(ctx, log, secret)
			}, nil); err != nil {
			slog.Error("queue panel proxy update", "err", err)
		}
	}
	return nil
}

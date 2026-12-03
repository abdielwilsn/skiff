package web

import (
	"strconv"
	"strings"

	"skiff/internal/store"
)

// The "Go to" palette (Ctrl+K): everything you might be looking for, with
// the words people use for it, so "ssl", "cron", "2fa" or "horizon" find the
// right page. The browser ranks matches as you type.

type paletteItem struct {
	Title   string `json:"t"`
	Sub     string `json:"s,omitempty"`
	URL     string `json:"u"`
	Words   string `json:"k,omitempty"` // keywords and synonyms
	Group   string `json:"g"`
	Icon    string `json:"i,omitempty"` // icon template name, or "site:<letter>"
	Post    bool   `json:"p,omitempty"` // an action: POST to URL
	Confirm string `json:"c,omitempty"` // ask first
	Field   string `json:"f,omitempty"` // extra form field "name=value"
	Ext     bool   `json:"x,omitempty"` // opens in a new tab
	Here    bool   `json:"h,omitempty"` // about the current site
}

const docsBase = "https://skiff-website-blush.vercel.app/docs"

var paletteDocs = []struct{ path, title, words string }{
	{"", "Introduction", "overview what is skiff"},
	{"/installation", "Installation", "install setup server ubuntu"},
	{"/first-deploy", "Your first deploy", "getting started tutorial"},
	{"/github", "Connecting GitHub", "oauth app organization repositories"},
	{"/sites", "Creating and managing sites", "maintenance daemons pages"},
	{"/deploys", "How deploys work", "releases rollback zero downtime"},
	{"/deploy-script", "The deploy script", "build composer npm"},
	{"/environment-variables", "Environment variables", "env dotenv secrets"},
	{"/environments", "Staging and environments", "promote preview pull request"},
	{"/commands-and-logs", "Commands and logs", "artisan logs"},
	{"/https", "Domains and HTTPS", "ssl certificate aliases redirects www cloudflare"},
	{"/laravel", "Laravel and PHP", "queue horizon scheduler octane reverb scout"},
	{"/javascript", "JavaScript apps and static sites", "node next nuxt vite"},
	{"/python", "Python apps", "django fastapi flask celery"},
	{"/rust", "Rust and Laravel Rust apps", "rust cargo axum actix rocket laravel rust binary compile"},
	{"/go", "Go apps", "go golang gin echo fiber chi binary compile"},
	{"/databases", "Databases, Redis and search", "mysql postgres meilisearch typesense"},
	{"/backups", "Backups and restores", "s3 restore nightly"},
	{"/importing", "Importing a database", "phpmyadmin dump sql upload"},
	{"/moving-servers", "Moving to a new server", "migrate migration"},
	{"/server", "Server and services", "performance php workers opcache"},
	{"/security", "Security", "firewall fail2ban updates 2fa"},
	{"/notifications", "Notifications", "alerts email slack discord telegram"},
	{"/troubleshooting", "Troubleshooting", "error 502 525 help problem"},
}

func (s *Server) paletteItems(p page) []paletteItem {
	var out []paletteItem
	add := func(it paletteItem) { out = append(out, it) }

	if p.Site != nil {
		x := *p.Site
		base := "/sites/" + strconv.FormatInt(x.ID, 10)
		sub := x.Domain
		pages := []struct{ title, path, icon, words string }{
			{"Overview", "", "i-grid", "home status summary runtime php node python version database redis search"},
			{"Deployments", "/deployments", "i-layers", "deploys releases rollback roll back history commits"},
			{"Environments", "/environments", "i-stack", "staging production promote branch copy"},
			{"Pull request previews", "/environments#previews", "i-github", "preview pr pull request review branch temporary"},
			{"Domains", "/domains#aliases", "i-globe-lg", "domain aliases alias www redirect add domain second domain"},
			{"HTTPS certificate", "/domains#https", "i-lock", "https ssl tls certificate lets encrypt letsencrypt cert secure padlock"},
			{"Change domain", "/domains#change", "i-globe-lg", "rename move domain subdomain url"},
			{"Queue workers & scheduler", "/processes#workers", "i-cpu", "queue worker workers jobs scheduler schedule:run artisan"},
			{"Daemons", "/processes#daemons", "i-cpu", "daemon horizon pulse nightwatch supervisor background process celery worker"},
			{"Cron jobs", "/processes#crons", "i-clock", "cron crontab schedule timer nightly hourly periodic"},
			{"Speed", "/speed", "i-gauge", "speed performance slow fast response time ttfb lighthouse pagespeed insights"},
			{"Logs", "/logs", "i-list", "logs errors laravel.log journal output exceptions"},
			{"Commands", "/commands", "i-terminal", "command artisan tinker migrate shell npm run console"},
			{"Env variables", "/env", "i-env", "env .env environment variables config secrets keys app_key"},
			{".env history", "/env/history", "i-clock", "env history versions restore undo previous changes"},
			{"Push to deploy", "/settings#autodeploy", "i-zap", "git github webhook auto deploy push branch"},
			{"Deploy script", "/settings#script", "i-terminal", "deploy script build composer npm commands"},
			{"Password protection", "/settings#protect", "i-lock", "password basic auth private hide protect staging login"},
			{"Delete site", "/settings#danger", "i-x", "delete remove destroy site"},
		}
		if x.HasApp() {
			pages = append(pages, struct{ title, path, icon, words string }{"App process", "/processes#app", "i-cpu", "start command restart app server port binary"})
		}
		if x.IsLaravel() {
			pages = append(pages,
				struct{ title, path, icon, words string }{"Reverb", "/processes#reverb", "i-cpu", "reverb websockets broadcasting echo pusher realtime"},
				struct{ title, path, icon, words string }{"Octane", "/processes#octane", "i-zap", "octane frankenphp swoole performance fast"})
		}
		for _, pg := range pages {
			add(paletteItem{Title: pg.title, Sub: sub, URL: base + pg.path, Words: pg.words, Group: "This site", Icon: pg.icon, Here: true})
		}
		if x.Status != store.SiteDeleting {
			add(paletteItem{Title: "Deploy " + x.Domain, Sub: "Pull " + x.Branch + " and go live", URL: base + "/deploy", Words: "deploy ship release publish redeploy", Group: "Actions", Icon: "i-rocket", Post: true, Here: true})
		}
		if x.DeployedAt != nil {
			if x.InMaintenance() {
				add(paletteItem{Title: "Bring " + x.Domain + " back up", Sub: "End maintenance mode", URL: base + "/maintenance", Field: "on=0", Words: "maintenance up online", Group: "Actions", Icon: "i-tool", Post: true, Here: true})
			} else {
				add(paletteItem{Title: "Maintenance mode", Sub: "Show visitors a \"back soon\" page", URL: base + "/maintenance", Field: "on=1", Words: "maintenance down offline 503", Group: "Actions", Icon: "i-tool", Post: true, Here: true,
					Confirm: "Put " + x.Domain + " into maintenance mode?"})
			}
			add(paletteItem{Title: "Run a speed test", Sub: x.Domain, URL: base + "/speed/test", Field: "path=/", Words: "speed test performance check", Group: "Actions", Icon: "i-gauge", Post: true, Here: true})
		}
	}

	for _, x := range p.AllSites {
		words := x.Repo + " " + x.EnvName() + " " + x.KindLabel()
		for _, a := range x.Aliases {
			words += " " + a.Domain
		}
		sub := x.KindLabel()
		if !x.IsProduction() {
			sub += " · " + x.EnvName()
		}
		if x.InMaintenance() {
			sub += " · maintenance"
		}
		add(paletteItem{Title: x.Domain, Sub: sub, URL: "/sites/" + strconv.FormatInt(x.ID, 10), Words: words, Group: "Sites", Icon: "site:" + initial(x.Domain)})
	}

	for _, pg := range []struct{ title, sub, url, icon, words string }{
		{"Sites", "All sites", "/", "i-grid", "dashboard home sites list"},
		{"New site", "Deploy a repository", "/sites/new", "i-plus", "new site create add deploy repository"},
		{"Server", "Health: CPU, memory, disk", "/server", "i-activity", "server health cpu memory ram disk load uptime services"},
		{"Performance", "PHP workers, MySQL memory, OPcache", "/server#performance", "i-gauge", "performance tuning php workers fpm opcache mysql memory buffer pool"},
		{"Databases", "MySQL, PostgreSQL, Redis", "/databases", "i-db", "database databases mysql postgres postgresql redis create db user password"},
		{"Search engines", "Meilisearch, Typesense", "/databases#search", "i-search-lg", "search meilisearch typesense scout full text"},
		{"Database browser", "Tables, rows and SQL", "/databases/browse", "i-db", "browse database browser tables rows sql query adminer phpmyadmin select table data"},
		{"Backups", "Nightly dumps, restore, off-site", "/backups", "i-archive", "backup backups restore s3 r2 b2 spaces download"},
		{"Import a database", "From a dump file", "/backups/import", "i-upload", "import dump sql phpmyadmin upload migrate"},
		{"Firewall", "Ports open to the internet", "/security#firewall", "i-shield", "firewall ufw ports open block close"},
		{"Brute-force protection", "fail2ban: ban password guessers", "/security#bruteforce", "i-shield", "fail2ban brute force ban banned unban ssh login attempts"},
		{"Security updates", "Install them automatically", "/security#updates", "i-refresh", "updates upgrades unattended security patches reboot apt"},
		{"Notifications", "Email, Slack, Discord, Telegram", "/notifications", "i-bell", "notifications alerts email slack discord telegram webhook notify"},
		{"Repositories", "From GitHub", "/repos", "i-github", "repositories repos github projects"},
		{"GitHub connection", "Settings", "/settings#github", "i-github", "github oauth connect disconnect token"},
		{"Two-factor login", "Settings", "/settings#security", "i-lock", "2fa two-factor totp authenticator login security sessions sign out password"},
		{"Panel address & HTTPS", "Settings", "/settings#panel", "i-globe-lg", "panel domain address url https certificate"},
	} {
		add(paletteItem{Title: pg.title, Sub: pg.sub, URL: pg.url, Words: pg.words, Group: "Pages", Icon: pg.icon})
	}

	for _, t := range []struct{ title, value, icon, words string }{
		{"Dark theme", "dark", "i-moon", "dark mode theme night appearance colours"},
		{"Light theme", "light", "i-sun", "light mode theme day appearance colours"},
		{"Match the system theme", "system", "i-monitor", "system auto theme appearance dark light mode"},
	} {
		if t.value != p.ThemeChoice {
			add(paletteItem{Title: t.title, Sub: "Appearance", URL: "#theme=" + t.value, Words: t.words, Group: "Actions", Icon: t.icon})
		}
	}

	if jobs, err := s.st.RecentJobs(8); err == nil {
		for _, j := range jobs {
			add(paletteItem{Title: j.Title, Sub: statusOf(j.Status).label + " · " + ago(j.CreatedAt), URL: "/jobs/" + strconv.FormatInt(j.ID, 10), Words: "job log " + j.Kind, Group: "Recent jobs", Icon: "i-list"})
		}
	}
	if dbs, err := s.st.Databases(); err == nil {
		for _, d := range dbs {
			sub := d.EngineLabel()
			if d.SiteDomain != "" {
				sub += " · " + d.SiteDomain
			}
			add(paletteItem{Title: d.Name, Sub: sub + " · browse", URL: "/databases/browse?src=" + d.Engine + ":" + d.Name, Words: "database browse tables rows sql " + d.Username, Group: "Databases", Icon: "i-db"})
		}
	}
	for _, d := range paletteDocs {
		add(paletteItem{Title: d.title, Sub: "Documentation", URL: docsBase + d.path, Words: "docs help guide how " + strings.ToLower(d.title) + " " + d.words, Group: "Docs", Icon: "i-book", Ext: true})
	}
	return out
}

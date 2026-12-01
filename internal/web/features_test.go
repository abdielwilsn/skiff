package web

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"skiff/internal/laravel"
	"skiff/internal/notify"
	"skiff/internal/store"
)

// sitePost calls a site handler with a form and returns the redirect and
// the flash message.
func postSite(t *testing.T, h func(http.ResponseWriter, *http.Request, store.Session), id int64, form url.Values, pathValues ...string) (string, string) {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.SetPathValue("id", strconv.FormatInt(id, 10))
	for i := 0; i+1 < len(pathValues); i += 2 {
		r.SetPathValue(pathValues[i], pathValues[i+1])
	}
	w := httptest.NewRecorder()
	h(w, r, store.Session{Username: "admin"})
	flash := ""
	for _, c := range w.Result().Cookies() {
		if c.Name == "skiff_flash" {
			flash, _ = url.QueryUnescape(c.Value)
		}
	}
	return w.Header().Get("Location"), flash
}

func TestAliases(t *testing.T) {
	s, f := newFakeServer(t)
	site := laravelSiteWithDatabases(t, s)
	other, _ := s.st.CreateSite(store.Site{Domain: "other.example.com", Repo: "o/x", Branch: "main", PHPVersion: "8.4", DeployScript: "true"})

	for dom, want := range map[string]string{
		"app.example.com":   "site's own domain",
		"other.example.com": "A site for other.example.com already exists",
		"not a domain":      "Enter a domain",
	} {
		if _, flash := postSite(t, s.addAlias, site.ID, url.Values{"domain": {dom}}); !strings.Contains(flash, want) {
			t.Errorf("%s: flash %q, want %q", dom, flash, want)
		}
	}
	loc, _ := postSite(t, s.addAlias, site.ID, url.Values{"domain": {"WWW.Example.com"}, "mode": {"redirect"}})
	if !strings.HasPrefix(loc, "/jobs/") {
		t.Fatalf("redirect = %q", loc)
	}
	waitJobs(t, s)
	got, _ := s.st.Site(site.ID)
	if len(got.Aliases) != 1 || got.Aliases[0] != (store.Alias{Domain: "www.example.com", Redirect: true}) {
		t.Fatalf("aliases = %+v", got.Aliases)
	}
	if !strings.Contains(strings.Join(f.stdins, "\n"), "return 301 http://app.example.com$request_uri;") {
		t.Error("the redirect wasn't written to Nginx")
	}
	// Taken by the first site now, for every other site and for new sites.
	if _, flash := postSite(t, s.addAlias, other, url.Values{"domain": {"www.example.com"}}); !strings.Contains(flash, "already another domain of app.example.com") {
		t.Errorf("alias reuse: %q", flash)
	}
	if msg := s.domainTaken(t.Context(), "www.example.com"); msg == "" {
		t.Error("domainTaken misses aliases")
	}
	postSite(t, s.aliasAction, site.ID, url.Values{"domain": {"www.example.com"}}, "action", "toggle")
	waitJobs(t, s)
	if got, _ = s.st.Site(site.ID); got.Aliases[0].Redirect {
		t.Error("toggle didn't switch to serving")
	}
	page := siteGet(t, s, s.siteDomainsPage, site.ID)
	if !strings.Contains(page, "www.example.com") || !strings.Contains(page, "Serves the site") {
		t.Error("domains page doesn't list the alias")
	}
	postSite(t, s.aliasAction, site.ID, url.Values{"domain": {"www.example.com"}}, "action", "remove")
	waitJobs(t, s)
	if got, _ = s.st.Site(site.ID); len(got.Aliases) != 0 {
		t.Errorf("after remove: %+v", got.Aliases)
	}
}

func TestHandAddedNamesAreKept(t *testing.T) {
	s, f := newFakeServer(t)
	site := laravelSiteWithDatabases(t, s)
	f.respond = func(script string, w io.Writer) bool {
		if strings.Contains(script, "location[[:space:]]/) main = 1") && strings.Contains(script, "print line\n    }\n    n = 0") && !strings.Contains(script, "SKIFF_ALIASES") {
			io.WriteString(w, "app.example.com krave.example.com\n")
			return true
		}
		return false
	}
	if !strings.Contains(siteGet(t, s, s.siteDomainsPage, site.ID), "Nginx also serves <strong>krave.example.com</strong>") {
		t.Error("page doesn't mention the hand-added name")
	}
	postSite(t, s.addAlias, site.ID, url.Values{"domain": {"www.example.com"}})
	waitJobs(t, s)
	got, _ := s.st.Site(site.ID)
	if len(got.Aliases) != 2 || got.Aliases[0].Domain != "krave.example.com" || got.Aliases[1].Domain != "www.example.com" {
		t.Errorf("aliases = %+v", got.Aliases)
	}
}

func TestDaemons(t *testing.T) {
	s, f := newFakeServer(t)
	site := laravelSiteWithDatabases(t, s)
	for form, want := range map[string]string{
		"name=my+daemon&command=php+artisan+horizon&processes=1": "lowercase",
		"name=horizon&command=&processes=1":                      "command to keep running",
		"name=horizon&command=x&processes=0":                     "between 1 and",
	} {
		v, _ := url.ParseQuery(form)
		if _, flash := postSite(t, s.saveDaemon, site.ID, v); !strings.Contains(flash, want) {
			t.Errorf("%s: %q", form, flash)
		}
	}
	postSite(t, s.saveDaemon, site.ID, url.Values{"name": {"horizon"}, "command": {"php artisan horizon"}, "processes": {"2"}})
	waitJobs(t, s)
	if _, flash := postSite(t, s.saveDaemon, site.ID, url.Values{"name": {"horizon"}, "command": {"x"}, "processes": {"1"}}); !strings.Contains(flash, "already a daemon called horizon") {
		t.Errorf("duplicate: %q", flash)
	}
	postSite(t, s.saveDaemon, site.ID, url.Values{"original": {"horizon"}, "name": {"horizon"}, "command": {"php artisan horizon"}, "processes": {"1"}})
	waitJobs(t, s)
	got, _ := s.st.Site(site.ID)
	if len(got.Daemons) != 1 || got.Daemons[0].Processes != 1 {
		t.Fatalf("daemons = %+v", got.Daemons)
	}
	if !strings.Contains(strings.Join(f.scripts, "\n"), "exec php artisan horizon") {
		t.Error("daemon unit not written")
	}
	page := siteGet(t, s, s.siteProcessesPage, site.ID)
	if !strings.Contains(page, "php artisan horizon") || !strings.Contains(page, `name="original" value="horizon"`) {
		t.Error("processes page doesn't show the daemon")
	}
	postSite(t, s.daemonAction, site.ID, url.Values{"daemon": {"horizon"}}, "action", "delete")
	waitJobs(t, s)
	if got, _ = s.st.Site(site.ID); len(got.Daemons) != 0 {
		t.Errorf("after delete: %+v", got.Daemons)
	}
}

func TestMaintenanceMode(t *testing.T) {
	s, f := newFakeServer(t)
	site := laravelSiteWithDatabases(t, s)
	postSite(t, s.setMaintenance, site.ID, url.Values{"on": {"1"}})
	waitJobs(t, s)
	got, _ := s.st.Site(site.ID)
	if !laravel.ValidMaintenanceSecret(got.Maintenance) || !strings.Contains(strings.Join(f.scripts, "\n"), "php artisan down --secret="+got.Maintenance) {
		t.Fatalf("secret %q, scripts don't put it down", got.Maintenance)
	}
	if !strings.Contains(siteGet(t, s, s.sitePage, site.ID), "In maintenance mode") {
		t.Error("no banner")
	}
	postSite(t, s.setMaintenance, site.ID, url.Values{"on": {"0"}})
	waitJobs(t, s)
	if got, _ = s.st.Site(site.ID); got.InMaintenance() {
		t.Error("still down")
	}
}

// hookServer collects notifications sent to a webhook.
func hookServer(t *testing.T) (string, func() []map[string]any) {
	var mu sync.Mutex
	var got []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var v map[string]any
		_ = json.NewDecoder(r.Body).Decode(&v)
		mu.Lock()
		got = append(got, v)
		mu.Unlock()
	}))
	t.Cleanup(srv.Close)
	return srv.URL, func() []map[string]any {
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			mu.Lock()
			n := len(got)
			mu.Unlock()
			if n > 0 {
				time.Sleep(100 * time.Millisecond)
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		mu.Lock()
		defer mu.Unlock()
		out := got
		got = nil
		return out
	}
}

func TestNotificationsOnHealthAndJobs(t *testing.T) {
	s, _ := newFakeServer(t)
	hook, received := hookServer(t)
	if err := s.saveNotifyConfig(notify.Config{Webhook: hook}); err != nil {
		t.Fatal(err)
	}
	// The server's own health loop takes a first sample when it starts;
	// start from a clean slate.
	time.Sleep(300 * time.Millisecond)
	s.notes.mu.Lock()
	s.notes.watch = nil
	s.notes.mu.Unlock()
	received()
	failed := laravel.Health{DiskUsed: 99, DiskAvail: 1, Services: []laravel.Unit{{Name: "mysql.service", State: "failed"}}}
	s.watchHealth(failed)
	if got := received(); len(got) != 0 {
		t.Errorf("one sample shouldn't alert: %v", got)
	}
	s.watchHealth(failed)
	titles := func(ms []map[string]any) string {
		var out []string
		for _, m := range ms {
			out = append(out, m["title"].(string))
		}
		return strings.Join(out, " | ")
	}
	if got := titles(received()); !strings.Contains(got, "The disk is nearly full") || !strings.Contains(got, "mysql.service stopped") {
		t.Errorf("alerts = %q", got)
	}
	s.watchHealth(failed)
	if got := received(); len(got) != 0 {
		t.Errorf("repeated alert: %v", titles(got))
	}
	ok := laravel.Health{DiskUsed: 10, DiskAvail: 90}
	s.watchHealth(ok)
	s.watchHealth(ok)
	if got := titles(received()); !strings.Contains(got, "The disk has room again") || !strings.Contains(got, "mysql.service is running again") {
		t.Errorf("recoveries = %q", got)
	}

	site := laravelSiteWithDatabases(t, s)
	_ = s.st.SetDeployScript(site.ID, "exit 3")
	id := site.ID
	jid, err := s.runner.Enqueue(&id, "deploy", "Deploy app.example.com", func(ctx context.Context, w io.Writer) error {
		io.WriteString(w, "Building…\nboom\n")
		return errBoom
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	waitJobs(t, s)
	got := received()
	if len(got) != 1 || got[0]["title"] != "Deploy failed: app.example.com" || !strings.Contains(got[0]["detail"].(string), "boom") {
		t.Errorf("deploy notification = %v (job %d)", got, jid)
	}
	// Turned off: nothing sent.
	_ = s.saveNotifyConfig(notify.Config{Webhook: hook, Events: map[string]bool{notify.EventDeployFailed: false}})
	s.runner.Enqueue(&id, "deploy", "Deploy app.example.com", func(ctx context.Context, w io.Writer) error { return errBoom }, nil)
	waitJobs(t, s)
	if got := received(); len(got) != 0 {
		t.Errorf("sent although turned off: %v", got)
	}
}

func TestNotificationSettingsKeepSecrets(t *testing.T) {
	s, _ := newFakeServer(t)
	_ = s.saveNotifyConfig(notify.Config{Slack: "https://hooks.slack.com/services/T/B/secret", SMTPHost: "smtp.example.com", SMTPPort: 587, EmailTo: "me@example.com", SMTPPassword: "pw-secret"})
	r := httptest.NewRequest(http.MethodGet, "/notifications", nil)
	w := httptest.NewRecorder()
	s.notificationsPage(w, r, store.Session{Username: "admin"})
	if body := w.Body.String(); strings.Contains(body, "T/B/secret") || strings.Contains(body, "pw-secret") || !strings.Contains(body, maskValue) {
		t.Error("secrets shown on the page")
	}
	form := url.Values{"slack": {maskValue}, "smtp_password": {maskValue}, "email_to": {"me@example.com"}, "smtp_host": {"smtp.example.com"}, "smtp_port": {"587"}, "event_login": {"1"}}
	r = httptest.NewRequest(http.MethodPost, "/notifications", strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	s.saveNotifications(httptest.NewRecorder(), r, store.Session{})
	c := s.notifyConfig()
	if c.Slack != "https://hooks.slack.com/services/T/B/secret" || c.SMTPPassword != "pw-secret" || !c.Wants(notify.EventLogin) || c.Wants(notify.EventDeployFailed) {
		t.Errorf("config after save = %+v", c)
	}
}

func TestSecurityPageAndPorts(t *testing.T) {
	s, f := newFakeServer(t)
	f.respond = func(script string, w io.Writer) bool {
		if strings.Contains(script, "ufwstatus=") {
			io.WriteString(w, "ssh=22\nssh=2222\nufw=installed\nufwstatus=active\nrule=22/tcp ALLOW Anywhere # skiff: SSH\nfail2ban=on\njail=sshd|1|4|203.0.113.9 198.51.100.7\nautoupdates=on\n")
			return true
		}
		return false
	}
	r := httptest.NewRequest(http.MethodGet, "/security", nil)
	w := httptest.NewRecorder()
	s.securityPage(w, r, store.Session{Username: "admin"})
	body := w.Body.String()
	for _, want := range []string{"22, 2222", "<code>203.0.113.9</code>", "Save rules", "stays open"} {
		if !strings.Contains(body, want) {
			t.Errorf("security page lacks %q", want)
		}
	}
	form := url.Values{"on": {"1"}, "ports": {"8080, 22; rm -rf /"}}
	r = httptest.NewRequest(http.MethodPost, "/security/firewall", strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w = httptest.NewRecorder()
	s.setFirewall(w, r, store.Session{})
	if loc := w.Header().Get("Location"); loc != "/security#firewall" {
		t.Errorf("bad ports went through: %s", loc)
	}
}

var errBoom = errors.New("exit status 3")

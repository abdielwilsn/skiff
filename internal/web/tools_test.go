package web

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"skiff/internal/store"
)

func TestEnvDiffAndHistory(t *testing.T) {
	c := diffEnv("A=1\nB=2\n# x\nC=3\n", "A=1\nB=20\nD=4\n")
	if strings.Join(c.Added, ",") != "D" || strings.Join(c.Changed, ",") != "B" || strings.Join(c.Removed, ",") != "C" {
		t.Errorf("diff = %+v", c)
	}
	s, f := newFakeServer(t)
	site := laravelSiteWithDatabases(t, s)
	live := "APP_NAME=Shop\nAPP_DEBUG=true\n"
	f.respond = func(script string, w io.Writer) bool {
		if strings.Contains(script, `cat -- "$ENVF"`) {
			io.WriteString(w, live)
			return true
		}
		return false
	}
	siteGet(t, s, s.envPage, site.ID) // records what the server has
	form := url.Values{"env": {"APP_NAME=Shop\nAPP_DEBUG=false\nNEW=1\n"}}
	r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.SetPathValue("id", strconv.FormatInt(site.ID, 10))
	s.saveEnv(httptest.NewRecorder(), r, store.Session{})
	live = "APP_NAME=Shop\nAPP_DEBUG=false\nNEW=1\n"
	vs, _ := s.st.EnvVersions(site.ID, 10)
	if len(vs) != 2 || vs[0].Note != "Saved in the editor" || vs[1].Note != "Changed outside the editor" {
		t.Fatalf("versions = %+v", vs)
	}
	page := siteGet(t, s, s.envHistoryPage, site.ID)
	for _, want := range []string{"+ NEW", "~ APP_DEBUG", "Live now", "Restore this version"} {
		if !strings.Contains(page, want) {
			t.Errorf("history page lacks %q", want)
		}
	}
	// Restoring writes the old content back and keeps a version for it.
	postSite(t, s.restoreEnv, site.ID, url.Values{"version": {strconv.FormatInt(vs[1].ID, 10)}})
	if !strings.Contains(strings.Join(f.stdins, "\n"), "APP_DEBUG=true") {
		t.Error("restore didn't write the old .env")
	}
	if vs, _ = s.st.EnvVersions(site.ID, 10); !strings.HasPrefix(vs[0].Note, "Restored") {
		t.Errorf("after restore: %+v", vs[0])
	}
}

func TestCronAndProtectHandlers(t *testing.T) {
	s, f := newFakeServer(t)
	site := laravelSiteWithDatabases(t, s)
	if _, flash := postSite(t, s.saveCron, site.ID, url.Values{"name": {"report"}, "schedule": {"61 * * * *"}, "command": {"php artisan report"}}); !strings.Contains(flash, "schedule doesn't work") {
		t.Errorf("bad schedule: %q", flash)
	}
	postSite(t, s.saveCron, site.ID, url.Values{"name": {"report"}, "schedule": {"0 6 * * 1"}, "command": {"php artisan report"}})
	waitJobs(t, s)
	got, _ := s.st.Site(site.ID)
	if len(got.Crons) != 1 || !strings.Contains(strings.Join(f.scripts, "\n"), "CAL='Mon *-*-* 6:0:00'") {
		t.Fatalf("crons = %+v", got.Crons)
	}
	if !strings.Contains(siteGet(t, s, s.siteProcessesPage, site.ID), "Mon *-*-* 6:0:00") {
		t.Error("processes page doesn't show the job")
	}
	if _, flash := postSite(t, s.setProtect, site.ID, url.Values{"on": {"1"}, "username": {"team"}, "password": {"short"}}); !strings.Contains(flash, "at least 8") {
		t.Errorf("short password: %q", flash)
	}
	postSite(t, s.setProtect, site.ID, url.Values{"on": {"1"}, "username": {"team"}, "password": {"correct horse"}, "ips": {"203.0.113.7"}})
	waitJobs(t, s)
	got, _ = s.st.Site(site.ID)
	if got.Protect == nil || got.Protect.Username != "team" || !strings.HasPrefix(got.Protect.Hash, "$2") || got.Protect.AllowIPs[0] != "203.0.113.7" {
		t.Fatalf("protect = %+v", got.Protect)
	}
	hash := got.Protect.Hash
	postSite(t, s.setProtect, site.ID, url.Values{"on": {"1"}, "username": {"team"}, "password": {""}})
	waitJobs(t, s)
	if got, _ = s.st.Site(site.ID); got.Protect.Hash != hash {
		t.Error("an empty password should keep the old one")
	}
	postSite(t, s.setProtect, site.ID, url.Values{"on": {"0"}})
	waitJobs(t, s)
	if got, _ = s.st.Site(site.ID); got.Protect != nil {
		t.Error("still protected")
	}
}

func TestPullRequestPreviews(t *testing.T) {
	s, _ := newFakeServer(t)
	prod := laravelSiteWithDatabases(t, s)
	_ = s.st.SetSetting(keyMySQLInstalled, "1")
	_ = s.st.SetAutoDeploy(prod.ID, true, "hooksecret", 0)
	_ = s.st.SetSitePreviews(prod.ID, "preview.example.com")
	_ = s.st.SetSiteHTTPS(prod.ID, true)
	id := strconv.FormatInt(prod.ID, 10)
	pr := func(action, repo string) *httptest.ResponseRecorder {
		body := fmt.Sprintf(`{"action":%q,"number":42,"pull_request":{"title":"New checkout","head":{"ref":"feature/checkout","sha":"abcdef1234567","repo":{"full_name":%q}}}}`, action, repo)
		return deliver(s, id, "pull_request", body, signBody("hooksecret", body))
	}
	if w := pr("opened", "someone/fork"); !strings.Contains(w.Body.String(), "forks aren't previewed") {
		t.Errorf("fork: %s", w.Body.String())
	}
	if w := pr("opened", "o/app"); w.Code != http.StatusAccepted || !strings.Contains(w.Body.String(), "https://pr-42.preview.example.com") {
		t.Fatalf("open: %d %s", w.Code, w.Body.String())
	}
	waitJobs(t, s)
	env, ok := s.previewOf(prod, 42)
	if !ok || env.Branch != "feature/checkout" || env.Domain != "pr-42.preview.example.com" || env.ParentID != prod.ID {
		t.Fatalf("preview = %+v", env)
	}
	if db, err := s.st.DatabaseForSite(env.ID); err != nil || db.Name == "app_example_com" {
		t.Errorf("preview should get its own database: %+v %v", db, err)
	}
	if jobs, _ := s.st.SiteJobs(env.ID, 10); len(jobs) < 2 {
		t.Errorf("expected a deploy and HTTPS job, got %d", len(jobs))
	}
	if w := pr("synchronize", "o/app"); !strings.Contains(w.Body.String(), "deploying the preview") {
		t.Errorf("synchronize: %s", w.Body.String())
	}
	waitJobs(t, s)
	if w := pr("closed", "o/app"); w.Code != http.StatusAccepted {
		t.Errorf("close: %d %s", w.Code, w.Body.String())
	}
	waitJobs(t, s)
	if _, ok := s.previewOf(prod, 42); ok {
		t.Error("preview still there after the pull request closed")
	}
	_ = s.st.SetSitePreviews(prod.ID, "")
	if w := pr("opened", "o/app"); !strings.Contains(w.Body.String(), "previews are off") {
		t.Errorf("off: %s", w.Body.String())
	}
}

func TestPaletteIndex(t *testing.T) {
	s, _ := newFakeServer(t)
	site := laravelSiteWithDatabases(t, s)
	_ = s.st.SetSiteAliases(site.ID, []store.Alias{{Domain: "shop.example.com"}})
	page := siteGet(t, s, s.sitePage, site.ID)
	i := strings.Index(page, `<script type="application/json" id="palette-data">`)
	if i < 0 {
		t.Fatal("no palette data")
	}
	raw := page[i+len(`<script type="application/json" id="palette-data">`):]
	raw = raw[:strings.Index(raw, "</script>")]
	var items []paletteItem
	if err := json.Unmarshal([]byte(raw), &items); err != nil {
		t.Fatalf("palette JSON: %v\n%s", err, raw[:200])
	}
	find := func(title string) *paletteItem {
		for i := range items {
			if items[i].Title == title {
				return &items[i]
			}
		}
		return nil
	}
	if it := find("HTTPS certificate"); it == nil || !strings.Contains(it.Words, "ssl") || !it.Here {
		t.Error("the site's HTTPS section isn't findable by 'ssl'")
	}
	if it := find("Deploy app.example.com"); it == nil || !it.Post {
		t.Error("no deploy action")
	}
	if it := find("app.example.com"); it == nil || !strings.Contains(it.Words, "shop.example.com") {
		t.Error("sites aren't findable by their aliases")
	}
	if find("Two-factor login") == nil || find("Cron jobs") == nil || find("Troubleshooting") == nil {
		t.Error("pages, sections or docs missing")
	}
}

func TestOverviewLivePicture(t *testing.T) {
	s, f := newFakeServer(t)
	site := laravelSiteWithDatabases(t, s)
	now := time.Now().Unix() / 3600
	f.respond = func(script string, w io.Writer) bool {
		switch {
		case strings.Contains(script, "SKIFF_AWK") || strings.Contains(script, "skiff:timing begin"):
			fmt.Fprintf(w, "logging\nn 40\nst 2xx 39\nst 5xx 1\nms 30 30\nms 300 10\nu 40 3000 300 1 /\nh %d 20 600 0\nh %d 20 2400 1\n", now-1, now)
			return true
		case strings.Contains(script, ".skiff-revision") && strings.Contains(script, "releases"):
			io.WriteString(w, "20261201100000|a1b2c3d Fix the checkout|0123456789abcdef0123456789abcdef01234567|current\n")
			return true
		}
		return false
	}
	page := siteGet(t, s, s.sitePage, site.ID)
	for _, want := range []string{`class="spark-line" d="M`, "Response time · last 24 h", "<strong>40</strong>", `data-site-icon="/sites/`} {
		if !strings.Contains(page, want) {
			t.Errorf("overview lacks %q", want)
		}
	}
	if line, _, pts := spark(nil); line != "" || pts != nil {
		t.Error("spark of nothing should be empty")
	}
}

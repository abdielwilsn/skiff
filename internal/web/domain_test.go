package web

import (
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"skiff/internal/store"
)

// Changing a deployed site's domain moves it on the server, records the new
// domain (HTTPS off until a certificate is issued for it), and deploys the
// site again at its new path.
func TestChangeDomain(t *testing.T) {
	s, f := newFakeServer(t)
	site := laravelSiteWithDatabases(t, s)
	_ = s.st.SetSiteHTTPS(site.ID, true)
	other, _ := s.st.CreateSite(store.Site{Domain: "taken.example.com", Repo: "o/x", Branch: "main", PHPVersion: "8.4"})
	_ = other

	for _, c := range []struct{ domain, confirm, want string }{
		{"not a domain", "1", "Enter a domain"},
		{"app.example.com", "1", "already"},
		{"taken.example.com", "1", "already exists"},
		{"use.example.com", "", "Tick the box"},
	} {
		w := sitePostForm(s, withSite(s.changeDomain, site.ID), url.Values{"domain": {c.domain}, "confirm": {c.confirm}})
		if !strings.Contains(flashOf(w.Result().Cookies()), c.want) {
			t.Errorf("%q: flash %q, want %q", c.domain, flashOf(w.Result().Cookies()), c.want)
		}
	}
	if f.ran("mv -T") != 0 {
		t.Fatal("moved files for a rejected change")
	}

	sitePostForm(s, withSite(s.changeDomain, site.ID), url.Values{"domain": {"Use.Example.com "}, "confirm": {"1"}})
	jobs := waitJobs(t, s)
	if len(jobs) < 2 {
		t.Fatalf("want the change and a deploy, got %+v", jobs)
	}
	for _, j := range jobs {
		if j.Status != store.JobSuccess {
			t.Errorf("job %q: %s", j.Title, j.Status)
		}
	}
	cur, _ := s.st.Site(site.ID)
	if cur.Domain != "use.example.com" || cur.HTTPS {
		t.Errorf("site is %s (https=%v)", cur.Domain, cur.HTTPS)
	}
	if f.ran("mv -T -- \"$OLD\" \"$NEW\"") != 1 || f.ran("P=skiff-app.example.com") == 0 {
		t.Error("the folder wasn't moved or the old units weren't stopped")
	}
	var nginx bool
	for _, in := range f.stdins {
		if strings.Contains(in, "server_name use.example.com;") {
			nginx = true
		}
	}
	if !nginx {
		t.Error("no Nginx config for the new domain")
	}
	var deployed bool
	for _, j := range jobs {
		if strings.HasPrefix(j.Title, "Deploy use.example.com") {
			deployed = true
		}
	}
	if !deployed {
		t.Errorf("no deploy at the new domain: %+v", jobs)
	}
	if f.ran("--cert-name 'app.example.com'") == 0 && f.ran("--cert-name app.example.com") == 0 {
		t.Error("the old certificate wasn't deleted")
	}
}

// A site that was never deployed only changes its record.
func TestChangeDomainNotDeployed(t *testing.T) {
	s, f := newFakeServer(t)
	id, _ := s.st.CreateSite(store.Site{Domain: "new.example.com", Repo: "o/x", Branch: "main", PHPVersion: "8.4"})
	sitePostForm(s, withSite(s.changeDomain, id), url.Values{"domain": {"other.example.com"}, "confirm": {"1"}})
	cur, _ := s.st.Site(id)
	if cur.Domain != "other.example.com" || f.ran("mv -T") != 0 || f.ran("sites-available") != 0 {
		t.Errorf("domain %s; files or Nginx touched", cur.Domain)
	}
}

// withSite gives a handler the {id} path value of a site route.
func withSite(h handler, id int64) handler {
	return func(w http.ResponseWriter, r *http.Request, sess store.Session) {
		r.SetPathValue("id", strconv.FormatInt(id, 10))
		h(w, r, sess)
	}
}

// flashOf returns the flash message a response set, if any.
func flashOf(cookies []*http.Cookie) string {
	for _, c := range cookies {
		if c.Name == "skiff_flash" {
			v, _ := url.QueryUnescape(c.Value)
			return v
		}
	}
	return ""
}

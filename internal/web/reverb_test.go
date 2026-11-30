package web

import (
	"io"
	"net/url"
	"strings"
	"testing"

	"skiff/internal/store"
)

// Turning Reverb on writes its .env settings, starts the service and adds
// the Nginx paths, records it, and deploys so the front end is built with
// the new address. Turning it off stops it and removes the paths.
func TestReverbOnOff(t *testing.T) {
	s, f := newFakeServer(t)
	site := laravelSiteWithDatabases(t, s)
	f.respond = func(script string, w io.Writer) bool {
		if strings.Contains(script, `cat -- "$ENVF"`) { // ReadEnv
			io.WriteString(w, "APP_NAME=Krave\nREVERB_APP_ID=123456\nREVERB_APP_KEY=abc123\nREVERB_APP_SECRET=x\n")
			return true
		}
		return false
	}
	sitePostForm(s, withSite(s.setReverb, site.ID), url.Values{"on": {"1"}})
	jobs := waitJobs(t, s)
	cur, _ := s.st.Site(site.ID)
	if !cur.Reverb {
		t.Fatalf("Reverb not recorded; jobs %+v", jobs)
	}
	// Started by the job, and again by the deploy that follows.
	if f.ran("reverb:start --host=127.0.0.1 --port=20001") != 2 {
		t.Error("the Reverb unit wasn't written for port 20001 by the job and the deploy")
	}
	var nginx bool
	for _, in := range f.stdins {
		if strings.Contains(in, "location = /app/abc123 {") && strings.Contains(in, "location ^~ /apps/123456/ {") && strings.Contains(in, "proxy_pass http://127.0.0.1:20001;") {
			nginx = true
		}
	}
	if !nginx {
		t.Error("Nginx didn't get Reverb's exact paths")
	}
	var deployed bool
	for _, j := range jobs {
		if strings.HasPrefix(j.Title, "Deploy app.example.com (Reverb settings)") {
			deployed = true
		}
	}
	if !deployed {
		t.Errorf("no deploy after REVERB_HOST changed: %+v", jobs)
	}

	sitePostForm(s, withSite(s.setReverb, site.ID), url.Values{"on": {"0"}})
	waitJobs(t, s)
	cur, _ = s.st.Site(site.ID)
	if cur.Reverb || f.ran("disable --now 'skiff-app.example.com-reverb.service'") != 1 {
		t.Errorf("Reverb still on (%v) or not stopped", cur.Reverb)
	}

	// Not for other kinds of site.
	id, _ := s.st.CreateSite(store.Site{Domain: "node.example.com", Repo: "o/n", Branch: "main", Kind: store.KindNode, PHPVersion: "8.4"})
	_ = s.st.MarkSiteDeployed(id)
	w := sitePostForm(s, withSite(s.setReverb, id), url.Values{"on": {"1"}})
	if !strings.Contains(flashOf(w.Result().Cookies()), "Laravel") {
		t.Error("Reverb offered to a Node site")
	}
}

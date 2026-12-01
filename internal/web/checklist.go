package web

import (
	"net/http"

	"skiff/internal/store"
)

// The first-run checklist on the dashboard: what makes a fresh server ready
// for real work. Each item ticks itself off; the card goes once all are done
// or it's dismissed.

const keyChecklistHidden = "checklist_hidden"

type checkItem struct {
	Title, Hint, URL string
	Done             bool
}

func (s *Server) checklist(all []store.Site) ([]checkItem, int) {
	if v, _ := s.st.Setting(keyChecklistHidden); v == "1" {
		return nil, 0
	}
	deployed := false
	for _, x := range all {
		if x.DeployedAt != nil {
			deployed = true
		}
	}
	fw, _ := s.st.Setting(keyFirewallPanel)
	items := []checkItem{
		{"Prepare the server", "Nginx, PHP, Composer and the site user.", "/#provision", s.provisioned()},
		{"Give the panel its own address", "A domain with HTTPS, so GitHub can reach it and logins are encrypted.", "/settings#panel", s.panelHTTPSDomain() != ""},
		{"Connect GitHub", "Pick repositories, and deploy on every push.", "/settings#github", s.githubToken() != ""},
		{"Deploy your first site", "Point a repository at a domain.", "/sites/new", deployed},
		{"Lock the server down", "Firewall, brute-force protection, security updates.", "/security", fw != ""},
		{"Get told when something breaks", "Email, Slack, Discord or Telegram.", "/notifications", len(s.notifyConfig().Channels()) > 0},
	}
	done := 0
	for _, it := range items {
		if it.Done {
			done++
		}
	}
	if done == len(items) {
		return nil, done
	}
	return items, done
}

func (s *Server) hideChecklist(w http.ResponseWriter, r *http.Request, _ store.Session) {
	_ = s.st.SetSetting(keyChecklistHidden, "1")
	setFlash(w, "ok", "Hidden. Everything on it is still in the sidebar.")
	redirect(w, r, "/")
}

package web

import (
	"context"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"skiff/internal/laravel"
	"skiff/internal/store"
)

// The Security page: firewall, brute-force protection and automatic
// security updates (see laravel/security.go).

const (
	keyFirewallPorts = "firewall_ports" // extra ports to allow, as typed
	keyFirewallPanel = "firewall_panel" // "0": the panel's own port is closed (only with an HTTPS domain)
	keyMeiliKey      = "meilisearch_key"
	keyTypesenseKey  = "typesense_key"
)

// searchKey is the admin key of an installed search engine, or "".
func (s *Server) searchKey(engine string) string {
	var k string
	switch engine {
	case store.SearchMeilisearch:
		k = keyMeiliKey
	case store.SearchTypesense:
		k = keyTypesenseKey
	default:
		return ""
	}
	if v, _ := s.st.Setting(engine + "_installed"); v != "1" && !s.cfg.DryRun {
		return ""
	}
	v, _ := s.st.Setting(k)
	return v
}

type serverSecurityData struct {
	Status      laravel.SecurityStatus
	Err         string
	Ports       string
	PanelPort   int
	PanelOpen   bool // keep the panel's port open
	PanelForced bool // it has to stay open: the panel has no HTTPS domain
	PanelDomain string
	Busy        bool
}

func (s *Server) securityPage(w http.ResponseWriter, r *http.Request, sess store.Session) {
	d := serverSecurityData{PanelDomain: s.panelHTTPSDomain()}
	d.PanelPort, _ = strconv.Atoi(s.panelPort())
	d.Ports, _ = s.st.Setting(keyFirewallPorts)
	v, _ := s.st.Setting(keyFirewallPanel)
	d.PanelForced = d.PanelDomain == ""
	d.PanelOpen = v != "0" || d.PanelForced
	if j, err := s.st.LatestJob("security"); err == nil && !j.Done() {
		d.Busy = true
	}
	if !s.cfg.DryRun {
		ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
		st, err := s.deployer.SecurityStatus(ctx)
		cancel()
		if err != nil {
			d.Err = "Couldn't read the server's security settings: " + err.Error()
		}
		d.Status = st
	}
	s.render(w, r, "security", http.StatusOK, pageFor(sess, "Security", "security", d))
}

func (s *Server) securityJob(w http.ResponseWriter, r *http.Request, title string, fn func(ctx context.Context, log io.Writer) error) {
	if j, err := s.st.LatestJob("security"); err == nil && !j.Done() {
		redirect(w, r, "/jobs/"+strconv.FormatInt(j.ID, 10))
		return
	}
	id, err := s.runner.Enqueue(nil, "security", title, fn, nil)
	if err != nil {
		s.serverError(w, err)
		return
	}
	redirect(w, r, "/jobs/"+strconv.FormatInt(id, 10))
}

func (s *Server) setFirewall(w http.ResponseWriter, r *http.Request, _ store.Session) {
	if r.FormValue("on") != "1" {
		s.securityJob(w, r, "Turn the firewall off", s.deployer.DisableFirewall)
		return
	}
	raw := strings.TrimSpace(r.FormValue("ports"))
	ports, err := laravel.ParsePorts(raw)
	if err != nil {
		setFlash(w, "err", strings.ToUpper(err.Error()[:1])+err.Error()[1:]+".")
		redirect(w, r, "/security#firewall")
		return
	}
	panel, _ := strconv.Atoi(s.panelPort())
	keepPanel := r.FormValue("panel") == "1" || s.panelHTTPSDomain() == ""
	_ = s.st.SetSetting(keyFirewallPorts, strings.Join(ports, ", "))
	_ = s.st.SetSetting(keyFirewallPanel, map[bool]string{true: "1", false: "0"}[keepPanel])
	if !keepPanel {
		panel = 0
	}
	s.securityJob(w, r, "Turn the firewall on", func(ctx context.Context, log io.Writer) error {
		return s.deployer.EnableFirewall(ctx, log, panel, ports)
	})
}

func (s *Server) setFail2ban(w http.ResponseWriter, r *http.Request, _ store.Session) {
	if r.FormValue("on") != "1" {
		s.securityJob(w, r, "Turn brute-force protection off", s.deployer.DisableFail2ban)
		return
	}
	panel, _ := strconv.Atoi(s.panelPort())
	s.securityJob(w, r, "Turn brute-force protection on", func(ctx context.Context, log io.Writer) error {
		return s.deployer.EnableFail2ban(ctx, log, panel)
	})
}

func (s *Server) unban(w http.ResponseWriter, r *http.Request, _ store.Session) {
	jail, ip := r.FormValue("jail"), r.FormValue("ip")
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	var out strings.Builder
	if err := s.deployer.Unban(ctx, &out, jail, ip); err != nil {
		setFlash(w, "err", "Couldn't lift the ban: "+strings.TrimSpace(out.String()+" "+err.Error()))
	} else {
		setFlash(w, "ok", "Lifted the ban on "+ip+".")
	}
	redirect(w, r, "/security#bruteforce")
}

func (s *Server) setAutoUpdates(w http.ResponseWriter, r *http.Request, _ store.Session) {
	on, reboot := r.FormValue("on") == "1", r.FormValue("reboot") == "1"
	title := "Turn automatic security updates off"
	if on {
		title = "Turn automatic security updates on"
	}
	s.securityJob(w, r, title, func(ctx context.Context, log io.Writer) error {
		return s.deployer.SetAutoUpdates(ctx, log, on, reboot)
	})
}

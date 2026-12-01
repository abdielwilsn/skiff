package web

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"skiff/internal/laravel"
	"skiff/internal/notify"
	"skiff/internal/store"
)

// Notifications: Skiff tells you when something needs attention (a deploy
// or backup failed, the disk is filling up, a site's process stopped, a
// certificate is about to expire) by email, Slack, Discord, Telegram or a
// webhook. Settings live in one JSON setting; secrets in it (SMTP password,
// webhook URLs, the Telegram token) are never shown again on the page.

const keyNotify = "notifications"

// notifyState remembers what was last sent, for the settings page, and what
// the health watcher has already reported.
type notifyState struct {
	mu       sync.Mutex
	lastAt   time.Time
	lastMsg  string
	lastErr  string
	watch    map[string]*alertWatch
	certSeen map[string]bool // domain + expiry already reported
	certAt   time.Time
}

type alertWatch struct {
	seen, gone int
	active     bool
	msg        string
}

func (s *Server) notifyConfig() notify.Config {
	var c notify.Config
	if v, _ := s.st.Setting(keyNotify); v != "" {
		_ = json.Unmarshal([]byte(v), &c)
	}
	return c
}

func (s *Server) saveNotifyConfig(c notify.Config) error {
	b, err := json.Marshal(c)
	if err != nil {
		return err
	}
	return s.st.SetSetting(keyNotify, string(b))
}

// serverName is how notifications name this server.
func (s *Server) serverName() string {
	if d := s.panelHTTPSDomain(); d != "" {
		return d
	}
	h, _ := os.Hostname()
	return h
}

// notify sends m in the background if its event is wanted and somewhere to
// send it is set up.
func (s *Server) notify(m notify.Message) {
	c := s.notifyConfig()
	if !c.Wants(m.Event) || len(c.Channels()) == 0 {
		return
	}
	go s.deliver(c, m)
}

func (s *Server) deliver(c notify.Config, m notify.Message) error {
	if m.Server == "" {
		m.Server = s.serverName()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	err := notify.Send(ctx, c, m)
	s.notes.mu.Lock()
	s.notes.lastAt, s.notes.lastMsg = time.Now(), m.Title
	s.notes.lastErr = ""
	if err != nil {
		s.notes.lastErr = err.Error()
	}
	s.notes.mu.Unlock()
	if err != nil {
		slog.Warn("send notification", "title", m.Title, "err", err)
	}
	return err
}

// link is an absolute URL to a panel page, or "" while the panel has no
// public HTTPS address.
func (s *Server) link(path string) string {
	if b := s.publicHTTPSBase(); b != "" {
		return b + path
	}
	return ""
}

// jobFinished is called after every job; failures (and, if wanted,
// successful deploys) become notifications.
func (s *Server) jobFinished(id int64, err error) {
	j, gerr := s.st.Job(id)
	if gerr != nil {
		return
	}
	m := notify.Message{Title: j.Title, Link: s.link("/jobs/" + strconv.FormatInt(id, 10))}
	switch {
	case j.Kind == "deploy" && err != nil:
		m.Event, m.Level = notify.EventDeployFailed, "err"
		m.Title = "Deploy failed: " + strings.TrimPrefix(j.Title, "Deploy ")
	case j.Kind == "deploy":
		m.Event, m.Level = notify.EventDeployOK, "ok"
		m.Title = "Deployed " + strings.TrimPrefix(j.Title, "Deploy ")
		m.Body = "It's live."
		s.notify(m)
		return
	case strings.HasPrefix(j.Kind, "backup") && err != nil:
		m.Event, m.Level = notify.EventBackupFailed, "err"
		m.Title = "Backup failed: " + j.Title
	case err != nil:
		m.Event, m.Level = notify.EventJobFailed, "err"
		m.Title = "Failed: " + j.Title
	default:
		return
	}
	m.Body = "Error: " + err.Error()
	m.Detail = s.logTail(id, 3000)
	s.notify(m)
}

// logTail returns the end of a job's log.
func (s *Server) logTail(id int64, n int64) string {
	fi, err := os.Stat(s.runner.LogPath(id))
	if err != nil {
		return ""
	}
	off := fi.Size() - n
	if off < 0 {
		off = 0
	}
	data, _, err := s.runner.ReadLog(id, off)
	if err != nil {
		return ""
	}
	out := strings.TrimSpace(string(data))
	if off > 0 {
		if i := strings.IndexByte(out, '\n'); i >= 0 {
			out = out[i+1:]
		}
	}
	return out
}

// watchHealth turns the dashboard's health alerts into notifications: one
// when a problem has lasted a couple of samples (minutes), one when it's
// gone again.
func (s *Server) watchHealth(h laravel.Health) {
	current := map[string]string{}
	if d := h.DiskUsedPercent(); d >= diskWarnPct {
		current["disk"] = fmt.Sprintf("The disk is %.0f%% full (%s free).", d, humanBytes(h.DiskAvail))
	}
	if m := h.MemUsedPercent(); m >= memWarnPct {
		current["mem"] = fmt.Sprintf("Memory is %.0f%% used (%s available).", m, humanBytes(h.MemAvail))
	}
	for _, u := range h.FailedUnits() {
		current["unit:"+u.Name] = u.Name + " has stopped (systemd state: failed)."
	}
	var send []notify.Message
	s.notes.mu.Lock()
	if s.notes.watch == nil {
		s.notes.watch = map[string]*alertWatch{}
	}
	for key, msg := range current {
		w := s.notes.watch[key]
		if w == nil {
			w = &alertWatch{}
			s.notes.watch[key] = w
		}
		w.seen++
		w.gone = 0
		w.msg = msg
		need := 2
		if key == "mem" {
			need = 5 // memory use swings; only report it when it stays high
		}
		if !w.active && w.seen >= need {
			w.active = true
			send = append(send, notify.Message{Event: notify.EventServer, Level: "err", Title: alertTitle(key, false), Body: msg, Link: s.link("/server")})
		}
	}
	for key, w := range s.notes.watch {
		if _, ok := current[key]; ok {
			continue
		}
		w.gone++
		w.seen = 0
		if w.active && w.gone >= 2 {
			w.active = false
			send = append(send, notify.Message{Event: notify.EventServer, Level: "ok", Title: alertTitle(key, true), Link: s.link("/server")})
		}
		if !w.active && w.gone >= 2 {
			delete(s.notes.watch, key)
		}
	}
	s.notes.mu.Unlock()
	for _, m := range send {
		s.notify(m)
	}
}

func alertTitle(key string, resolved bool) string {
	name := map[string]string{"disk": "The disk is nearly full", "mem": "Memory is nearly full"}[key]
	unit := strings.TrimPrefix(key, "unit:")
	if strings.HasPrefix(key, "unit:") {
		name = unit + " stopped"
	}
	// skiff-<domain>-cron-<name>.service: a cron job whose last run failed.
	if dom, job, ok := strings.Cut(strings.TrimSuffix(strings.TrimPrefix(unit, "skiff-"), ".service"), "-cron-"); ok && strings.HasPrefix(key, "unit:") {
		if resolved {
			return "Cron job " + job + " of " + dom + " ran fine again"
		}
		return "Cron job " + job + " of " + dom + " failed"
	}
	if !resolved {
		return name
	}
	switch key {
	case "disk":
		return "The disk has room again"
	case "mem":
		return "Memory use is back to normal"
	}
	return strings.TrimPrefix(key, "unit:") + " is running again"
}

// checkCerts reports HTTPS certificates that expire within 14 days (certbot
// renews them 30 days ahead, so this means renewal keeps failing). It runs
// at most twice a day.
func (s *Server) checkCerts(ctx context.Context) {
	s.notes.mu.Lock()
	due := time.Since(s.notes.certAt) >= 12*time.Hour
	if due {
		s.notes.certAt = time.Now()
	}
	s.notes.mu.Unlock()
	if !due {
		return
	}
	sites, err := s.st.Sites()
	if err != nil {
		return
	}
	for _, site := range sites {
		if !site.HTTPS {
			continue
		}
		c, cancel := context.WithTimeout(ctx, 10*time.Second)
		exp, err := s.deployer.CertExpiry(c, site)
		cancel()
		if err != nil {
			continue
		}
		days := int(time.Until(exp).Hours() / 24)
		if days >= 14 {
			continue
		}
		key := site.Domain + "|" + exp.Format(time.DateOnly)
		s.notes.mu.Lock()
		seen := s.notes.certSeen[key]
		if s.notes.certSeen == nil {
			s.notes.certSeen = map[string]bool{}
		}
		s.notes.certSeen[key] = true
		s.notes.mu.Unlock()
		if seen {
			continue
		}
		s.notify(notify.Message{Event: notify.EventCert, Level: "warn",
			Title: fmt.Sprintf("%s's certificate expires in %d days", site.Domain, days),
			Body:  "certbot renews certificates 30 days before they expire, so renewing it has been failing. Check that the domain's DNS still points at this server and port 80 is open; the renewal log is in /var/log/letsencrypt/letsencrypt.log.",
			Link:  s.link(s.siteURL(site) + "/domains")})
	}
}

// ---- page ---------------------------------------------------------------------

type notificationsData struct {
	Config   notify.Config
	Events   []notify.Event
	Channels []string
	LastAt   time.Time
	LastMsg  string
	LastErr  string
	HasLink  bool
}

func (s *Server) notificationsPage(w http.ResponseWriter, r *http.Request, sess store.Session) {
	c := s.notifyConfig()
	d := notificationsData{Config: c, Events: notify.Events, Channels: c.Channels(), HasLink: s.publicHTTPSBase() != ""}
	// Secrets are never sent back to the browser; a field shows whether one is set.
	d.Config.SMTPPassword = mask(c.SMTPPassword)
	d.Config.Slack = mask(c.Slack)
	d.Config.Discord = mask(c.Discord)
	d.Config.TelegramToken = mask(c.TelegramToken)
	d.Config.Webhook = mask(c.Webhook)
	s.notes.mu.Lock()
	d.LastAt, d.LastMsg, d.LastErr = s.notes.lastAt, s.notes.lastMsg, s.notes.lastErr
	s.notes.mu.Unlock()
	s.render(w, r, "notifications", http.StatusOK, pageFor(sess, "Notifications", "notifications", d))
}

const maskValue = "••••••••"

func mask(v string) string {
	if v == "" {
		return ""
	}
	return maskValue
}

// keep returns the new value of a secret field: unchanged while it still
// shows the mask, cleared when emptied.
func keep(form, old string) string {
	form = strings.TrimSpace(form)
	if form == maskValue {
		return old
	}
	return form
}

func (s *Server) saveNotifications(w http.ResponseWriter, r *http.Request, _ store.Session) {
	old := s.notifyConfig()
	c := notify.Config{
		EmailTo:       strings.TrimSpace(r.FormValue("email_to")),
		SMTPHost:      strings.TrimSpace(r.FormValue("smtp_host")),
		SMTPUser:      strings.TrimSpace(r.FormValue("smtp_user")),
		SMTPPassword:  keep(r.FormValue("smtp_password"), old.SMTPPassword),
		SMTPFrom:      strings.TrimSpace(r.FormValue("smtp_from")),
		Slack:         keep(r.FormValue("slack"), old.Slack),
		Discord:       keep(r.FormValue("discord"), old.Discord),
		TelegramToken: keep(r.FormValue("telegram_token"), old.TelegramToken),
		TelegramChat:  strings.TrimSpace(r.FormValue("telegram_chat")),
		Webhook:       keep(r.FormValue("webhook"), old.Webhook),
		Events:        map[string]bool{},
	}
	if p := strings.TrimSpace(r.FormValue("smtp_port")); p != "" {
		c.SMTPPort, _ = strconv.Atoi(p)
	} else if c.SMTPHost != "" {
		c.SMTPPort = 587
	}
	if c.EmailTo == "" && c.SMTPHost == "" {
		c.SMTPPort, c.SMTPUser, c.SMTPPassword, c.SMTPFrom = 0, "", "", ""
	}
	for _, e := range notify.Events {
		c.Events[e.ID] = r.FormValue("event_"+e.ID) == "1"
	}
	if err := c.Validate(); err != nil {
		setFlash(w, "err", strings.ToUpper(err.Error()[:1])+err.Error()[1:]+".")
		redirect(w, r, "/notifications")
		return
	}
	if err := s.saveNotifyConfig(c); err != nil {
		s.serverError(w, err)
		return
	}
	if r.FormValue("test") == "1" {
		s.sendTest(w, r, c)
		return
	}
	if len(c.Channels()) == 0 {
		setFlash(w, "ok", "Saved. Add an email address or a chat app to start getting notifications.")
	} else {
		setFlash(w, "ok", "Saved. Notifications go to "+strings.Join(c.Channels(), ", ")+".")
	}
	redirect(w, r, "/notifications")
}

func (s *Server) sendTest(w http.ResponseWriter, r *http.Request, c notify.Config) {
	if len(c.Channels()) == 0 {
		setFlash(w, "err", "Saved, but there's nowhere to send a test yet: add an email address or a chat app.")
		redirect(w, r, "/notifications")
		return
	}
	err := s.deliver(c, notify.Message{Event: "test", Level: "ok", Title: "Test notification from Skiff",
		Body: "If you can read this, notifications from " + s.serverName() + " reach you here.", Link: s.link("/notifications")})
	if err != nil {
		setFlash(w, "err", "Saved, but the test didn't get through: "+err.Error())
	} else {
		setFlash(w, "ok", "Saved, and a test was sent to "+strings.Join(c.Channels(), ", ")+".")
	}
	redirect(w, r, "/notifications")
}

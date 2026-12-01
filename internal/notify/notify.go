// Package notify sends Skiff's notifications (a deploy failed, the disk is
// filling up…) by email and to chat apps.
package notify

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/mail"
	"net/smtp"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Events a notification can be about.
const (
	EventDeployFailed = "deploy_failed"
	EventDeployOK     = "deploy_ok"
	EventJobFailed    = "job_failed"
	EventBackupFailed = "backup_failed"
	EventServer       = "server" // disk, memory, services and site processes
	EventCert         = "cert"   // certificates about to expire
	EventLogin        = "login"  // someone logged in to the panel
)

// Event describes one kind of notification for the settings page.
type Event struct {
	ID, Label, Hint string
	Default         bool
}

// Events lists every event, in the order the settings page shows them.
var Events = []Event{
	{EventDeployFailed, "A deploy fails", "With the end of its log.", true},
	{EventDeployOK, "A deploy succeeds", "", false},
	{EventBackupFailed, "A backup fails", "", true},
	{EventJobFailed, "Another job fails", "Installs, HTTPS, commands and the like.", true},
	{EventServer, "Server trouble", "The disk or memory is nearly full, or a service or site process stops; and when it recovers.", true},
	{EventCert, "A certificate is about to expire", "If renewing it keeps failing, 14 days before it expires.", true},
	{EventLogin, "Someone logs in to the panel", "With their IP address.", false},
}

// Config is where notifications go and which ones are sent.
type Config struct {
	EmailTo      string `json:"email_to,omitempty"`
	SMTPHost     string `json:"smtp_host,omitempty"`
	SMTPPort     int    `json:"smtp_port,omitempty"`
	SMTPUser     string `json:"smtp_user,omitempty"`
	SMTPPassword string `json:"smtp_password,omitempty"`
	SMTPFrom     string `json:"smtp_from,omitempty"`

	Slack         string `json:"slack,omitempty"`   // incoming webhook URL
	Discord       string `json:"discord,omitempty"` // webhook URL
	TelegramToken string `json:"telegram_token,omitempty"`
	TelegramChat  string `json:"telegram_chat,omitempty"`
	Webhook       string `json:"webhook,omitempty"` // any URL that takes a JSON POST

	// Events maps an event to whether it's sent; events missing from it use
	// their default.
	Events map[string]bool `json:"events,omitempty"`
}

// Wants reports whether notifications about event are sent.
func (c Config) Wants(event string) bool {
	if v, ok := c.Events[event]; ok {
		return v
	}
	for _, e := range Events {
		if e.ID == event {
			return e.Default
		}
	}
	return false
}

// EmailOn reports whether email is set up.
func (c Config) EmailOn() bool { return c.EmailTo != "" && c.SMTPHost != "" }

// TelegramOn reports whether Telegram is set up.
func (c Config) TelegramOn() bool { return c.TelegramToken != "" && c.TelegramChat != "" }

// Channels names the places notifications go.
func (c Config) Channels() []string {
	var out []string
	if c.EmailOn() {
		out = append(out, "Email")
	}
	if c.Slack != "" {
		out = append(out, "Slack")
	}
	if c.Discord != "" {
		out = append(out, "Discord")
	}
	if c.TelegramOn() {
		out = append(out, "Telegram")
	}
	if c.Webhook != "" {
		out = append(out, "Webhook")
	}
	return out
}

var (
	telegramTokenRe = regexp.MustCompile(`^[0-9]{3,20}:[A-Za-z0-9_-]{20,80}$`)
	telegramChatRe  = regexp.MustCompile(`^(-?[0-9]{1,20}|@[A-Za-z0-9_]{4,64})$`)
	hostRe          = regexp.MustCompile(`^[A-Za-z0-9.-]{1,253}$`)
)

// Validate checks the settings and returns a message for the first problem.
func (c Config) Validate() error {
	if c.EmailTo != "" || c.SMTPHost != "" {
		if _, err := mail.ParseAddress(c.EmailTo); err != nil {
			return errors.New("enter the email address notifications go to")
		}
		if !hostRe.MatchString(c.SMTPHost) {
			return errors.New("enter your SMTP server's host name, e.g. smtp.postmarkapp.com")
		}
		if c.SMTPPort < 1 || c.SMTPPort > 65535 {
			return errors.New("enter your SMTP server's port, usually 587")
		}
		if c.SMTPFrom != "" {
			if _, err := mail.ParseAddress(c.SMTPFrom); err != nil {
				return errors.New("the From address isn't a valid email address")
			}
		}
	}
	for _, u := range []struct{ name, url, host string }{
		{"Slack", c.Slack, "hooks.slack.com"},
		{"Discord", c.Discord, ""},
		{"Webhook", c.Webhook, ""},
	} {
		if u.url == "" {
			continue
		}
		p, err := url.Parse(u.url)
		if err != nil || (p.Scheme != "https" && p.Scheme != "http") || p.Host == "" {
			return fmt.Errorf("the %s URL must start with https://", u.name)
		}
		if u.name != "Webhook" && p.Scheme != "https" {
			return fmt.Errorf("the %s URL must start with https://", u.name)
		}
		if u.host != "" && p.Hostname() != u.host {
			return fmt.Errorf("a Slack incoming webhook URL starts with https://%s/", u.host)
		}
	}
	if c.TelegramToken != "" || c.TelegramChat != "" {
		if !telegramTokenRe.MatchString(c.TelegramToken) {
			return errors.New("enter the bot token @BotFather gave you, like 123456:ABC-DEF…")
		}
		if !telegramChatRe.MatchString(c.TelegramChat) {
			return errors.New("enter the Telegram chat ID, a number like 123456789 (or -100… for a group)")
		}
	}
	return nil
}

// Message is one notification.
type Message struct {
	Event  string
	Level  string // "ok", "warn" or "err"
	Title  string // one line
	Body   string // a few lines of plain text
	Detail string // optional output (log lines), shown as code
	Link   string // optional link to the panel
	Server string // the server's name
}

func (m Message) icon() string {
	switch m.Level {
	case "ok":
		return "✅"
	case "warn":
		return "⚠️"
	}
	return "❌"
}

// Send delivers m to every channel that's set up. Errors from each channel
// are joined; the others still get the message.
func Send(ctx context.Context, c Config, m Message) error {
	var errs []error
	try := func(name string, fn func() error) {
		if err := fn(); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", name, err))
		}
	}
	if c.EmailOn() {
		try("email", func() error { return sendEmail(ctx, c, m) })
	}
	if c.Slack != "" {
		try("Slack", func() error { return sendSlack(ctx, c.Slack, m) })
	}
	if c.Discord != "" {
		try("Discord", func() error { return sendDiscord(ctx, c.Discord, m) })
	}
	if c.TelegramOn() {
		try("Telegram", func() error { return sendTelegram(ctx, c, m) })
	}
	if c.Webhook != "" {
		try("webhook", func() error { return sendWebhook(ctx, c.Webhook, m) })
	}
	return errors.Join(errs...)
}

var client = &http.Client{Timeout: 15 * time.Second}

func postJSON(ctx context.Context, u string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "Skiff")
	resp, err := client.Do(req)
	if err != nil {
		// Don't repeat the URL: it is the secret for these services.
		var ue *url.Error
		if errors.As(err, &ue) {
			return ue.Err
		}
		return err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	if resp.StatusCode >= 300 {
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return nil
}

// clip shortens s to n bytes at most, keeping its end (where a log's error is).
func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	s = s[len(s)-n:]
	if i := strings.IndexByte(s, '\n'); i >= 0 && i < 200 {
		s = s[i+1:]
	}
	return "…\n" + s
}

func sendSlack(ctx context.Context, u string, m Message) error {
	text := fmt.Sprintf("%s *%s*", m.icon(), m.Title)
	if m.Body != "" {
		text += "\n" + m.Body
	}
	if m.Detail != "" {
		text += "\n```" + clip(m.Detail, 2500) + "```"
	}
	if m.Link != "" {
		text += fmt.Sprintf("\n<%s|Open in Skiff>", m.Link)
	}
	return postJSON(ctx, u, map[string]any{"text": text})
}

func sendDiscord(ctx context.Context, u string, m Message) error {
	text := fmt.Sprintf("%s **%s**", m.icon(), m.Title)
	if m.Body != "" {
		text += "\n" + m.Body
	}
	if m.Link != "" {
		text += "\n<" + m.Link + ">"
	}
	if m.Detail != "" {
		room := 1900 - len(text)
		if room > 200 {
			text += "\n```" + clip(strings.ReplaceAll(m.Detail, "```", "'''"), room) + "```"
		}
	}
	return postJSON(ctx, u, map[string]any{"content": text, "allowed_mentions": map[string]any{"parse": []string{}}})
}

func sendTelegram(ctx context.Context, c Config, m Message) error {
	text := m.icon() + " " + m.Title
	if m.Body != "" {
		text += "\n" + m.Body
	}
	if m.Detail != "" {
		text += "\n\n" + clip(m.Detail, 2500)
	}
	if m.Link != "" {
		text += "\n\n" + m.Link
	}
	err := postJSON(ctx, "https://api.telegram.org/bot"+c.TelegramToken+"/sendMessage", map[string]any{
		"chat_id": c.TelegramChat, "text": text, "disable_web_page_preview": true,
	})
	if err != nil {
		// The token is part of the URL; make sure it never shows up in errors.
		return errors.New(strings.ReplaceAll(err.Error(), c.TelegramToken, "…"))
	}
	return nil
}

func sendWebhook(ctx context.Context, u string, m Message) error {
	return postJSON(ctx, u, map[string]any{
		"event": m.Event, "level": m.Level, "title": m.Title, "body": m.Body,
		"detail": m.Detail, "link": m.Link, "server": m.Server, "time": time.Now().UTC().Format(time.RFC3339),
	})
}

// ---- email --------------------------------------------------------------------

func sendEmail(ctx context.Context, c Config, m Message) error {
	from := c.SMTPFrom
	if from == "" {
		from = c.SMTPUser
		if _, err := mail.ParseAddress(from); err != nil {
			from = "skiff@" + strings.TrimPrefix(c.SMTPHost, "smtp.")
		}
	}
	fromAddr, err := mail.ParseAddress(from)
	if err != nil {
		return fmt.Errorf("invalid From address")
	}
	toAddr, err := mail.ParseAddress(c.EmailTo)
	if err != nil {
		return fmt.Errorf("invalid recipient")
	}
	var body strings.Builder
	body.WriteString(m.Body)
	if m.Detail != "" {
		body.WriteString("\n\n" + clip(m.Detail, 8000))
	}
	if m.Link != "" {
		body.WriteString("\n\nOpen in Skiff: " + m.Link)
	}
	body.WriteString("\n\n-- \nSent by Skiff")
	if m.Server != "" {
		body.WriteString(" on " + m.Server)
	}
	body.WriteString(". Change what you're told about on the panel's Notifications page.\n")

	subject := m.Title
	if m.Server != "" {
		subject = "[" + m.Server + "] " + subject
	}
	var msg bytes.Buffer
	fmt.Fprintf(&msg, "From: %s\r\nTo: %s\r\nSubject: %s\r\nDate: %s\r\nMIME-Version: 1.0\r\nContent-Type: text/plain; charset=utf-8\r\nContent-Transfer-Encoding: 8bit\r\nAuto-Submitted: auto-generated\r\n\r\n",
		fromAddr.String(), toAddr.String(), mime.QEncoding.Encode("utf-8", subject), time.Now().Format(time.RFC1123Z))
	msg.WriteString(strings.ReplaceAll(strings.ReplaceAll(body.String(), "\r\n", "\n"), "\n", "\r\n"))

	addr := net.JoinHostPort(c.SMTPHost, strconv.Itoa(c.SMTPPort))
	dialer := &net.Dialer{Timeout: 15 * time.Second}
	var conn net.Conn
	if c.SMTPPort == 465 {
		conn, err = tls.DialWithDialer(dialer, "tcp", addr, &tls.Config{ServerName: c.SMTPHost})
	} else {
		conn, err = dialer.DialContext(ctx, "tcp", addr)
	}
	if err != nil {
		return err
	}
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	} else {
		_ = conn.SetDeadline(time.Now().Add(30 * time.Second))
	}
	cl, err := smtp.NewClient(conn, c.SMTPHost)
	if err != nil {
		conn.Close()
		return err
	}
	defer cl.Close()
	if ok, _ := cl.Extension("STARTTLS"); ok && c.SMTPPort != 465 {
		if err := cl.StartTLS(&tls.Config{ServerName: c.SMTPHost}); err != nil {
			return err
		}
	}
	if c.SMTPUser != "" {
		// smtp.PlainAuth refuses to send the password without TLS (except to
		// localhost), so a server without STARTTLS fails here, as it should.
		if err := cl.Auth(smtp.PlainAuth("", c.SMTPUser, c.SMTPPassword, c.SMTPHost)); err != nil {
			return err
		}
	}
	if err := cl.Mail(fromAddr.Address); err != nil {
		return err
	}
	if err := cl.Rcpt(toAddr.Address); err != nil {
		return err
	}
	wc, err := cl.Data()
	if err != nil {
		return err
	}
	if _, err := wc.Write(msg.Bytes()); err != nil {
		return err
	}
	if err := wc.Close(); err != nil {
		return err
	}
	return cl.Quit()
}

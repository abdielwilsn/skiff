package notify

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestValidate(t *testing.T) {
	good := []Config{
		{},
		{EmailTo: "me@example.com", SMTPHost: "smtp.example.com", SMTPPort: 587},
		{Slack: "https://hooks.slack.com/services/T/B/x"},
		{Discord: "https://discord.com/api/webhooks/1/x"},
		{TelegramToken: "123456:ABCDEFGHIJKLMNOPQRSTUVWXYZ", TelegramChat: "-1001234"},
		{Webhook: "http://127.0.0.1:9999/hook"},
	}
	for _, c := range good {
		if err := c.Validate(); err != nil {
			t.Errorf("%+v: %v", c, err)
		}
	}
	bad := []Config{
		{EmailTo: "nope", SMTPHost: "smtp.example.com", SMTPPort: 587},
		{EmailTo: "me@example.com", SMTPHost: "smtp example.com", SMTPPort: 587},
		{EmailTo: "me@example.com", SMTPHost: "smtp.example.com"},
		{Slack: "https://evil.example.com/services/x"},
		{Discord: "http://discord.com/api/webhooks/1/x"},
		{Webhook: "ftp://example.com"},
		{TelegramToken: "token", TelegramChat: "1"},
	}
	for _, c := range bad {
		if err := c.Validate(); err == nil {
			t.Errorf("accepted %+v", c)
		}
	}
}

func TestWantsDefaults(t *testing.T) {
	var c Config
	if !c.Wants(EventDeployFailed) || c.Wants(EventDeployOK) || c.Wants(EventLogin) || c.Wants("nonsense") {
		t.Error("defaults wrong")
	}
	c.Events = map[string]bool{EventDeployFailed: false, EventLogin: true}
	if c.Wants(EventDeployFailed) || !c.Wants(EventLogin) {
		t.Error("explicit choices not used")
	}
}

func TestWebhookAndSlackPayloads(t *testing.T) {
	var got []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var v map[string]any
		_ = json.NewDecoder(r.Body).Decode(&v)
		got = append(got, v)
	}))
	defer srv.Close()
	c := Config{Webhook: srv.URL + "/hook", Slack: srv.URL + "/slack"}
	m := Message{Event: EventDeployFailed, Level: "err", Title: "Deploy failed: app.example.com", Body: "Error: exit 3", Detail: "line 1\nline 2", Link: "https://panel.example.com/jobs/4", Server: "srv1"}
	if err := Send(context.Background(), c, m); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("got %d posts", len(got))
	}
	slack, hook := got[0]["text"].(string), got[1]
	if !strings.Contains(slack, "*Deploy failed: app.example.com*") || !strings.Contains(slack, "```line 1\nline 2```") || !strings.Contains(slack, "<https://panel.example.com/jobs/4|Open in Skiff>") {
		t.Errorf("slack text = %q", slack)
	}
	if hook["event"] != EventDeployFailed || hook["server"] != "srv1" || hook["detail"] != "line 1\nline 2" {
		t.Errorf("webhook = %v", hook)
	}
}

func TestTelegramErrorHidesToken(t *testing.T) {
	// No network in tests: point at a closed port through a fake token, and
	// check the token doesn't appear in the error.
	old := client
	client = &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 401, Body: io.NopCloser(strings.NewReader(`{"ok":false,"description":"Unauthorized for ` + r.URL.String() + `"}`)), Header: http.Header{}}, nil
	})}
	t.Cleanup(func() { client = old })
	tok := "123456:ABCDEFGHIJKLMNOPQRSTUVWXYZ"
	err := Send(context.Background(), Config{TelegramToken: tok, TelegramChat: "1"}, Message{Title: "x"})
	if err == nil || strings.Contains(err.Error(), tok) {
		t.Errorf("err = %v", err)
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// fakeSMTP accepts one message on localhost (no TLS, which smtp.PlainAuth
// allows only for localhost) and returns what it was told.
func fakeSMTP(t *testing.T) (port int, got chan string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	got = make(chan string, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
		r := bufio.NewReader(conn)
		say := func(s string) { _, _ = io.WriteString(conn, s+"\r\n") }
		var log strings.Builder
		say("220 localhost ESMTP")
		for {
			line, err := r.ReadString('\n')
			if err != nil {
				return
			}
			line = strings.TrimRight(line, "\r\n")
			cmd := strings.ToUpper(line)
			switch {
			case strings.HasPrefix(cmd, "EHLO"):
				say("250-localhost")
				say("250 AUTH PLAIN")
			case strings.HasPrefix(cmd, "AUTH PLAIN"):
				b, _ := base64.StdEncoding.DecodeString(strings.TrimSpace(line[len("AUTH PLAIN"):]))
				log.WriteString("AUTH " + strings.ReplaceAll(string(b), "\x00", "|") + "\n")
				say("235 ok")
			case strings.HasPrefix(cmd, "MAIL FROM"), strings.HasPrefix(cmd, "RCPT TO"):
				log.WriteString(line + "\n")
				say("250 ok")
			case cmd == "DATA":
				say("354 go")
				for {
					l, err := r.ReadString('\n')
					if err != nil || l == ".\r\n" {
						break
					}
					log.WriteString(l)
				}
				say("250 queued")
			case cmd == "QUIT":
				say("221 bye")
				got <- log.String()
				return
			default:
				say("250 ok")
			}
		}
	}()
	return ln.Addr().(*net.TCPAddr).Port, got
}

func TestEmail(t *testing.T) {
	port, got := fakeSMTP(t)
	c := Config{EmailTo: "me@example.com", SMTPHost: "localhost", SMTPPort: port, SMTPUser: "user", SMTPPassword: "pw", SMTPFrom: "skiff@example.com"}
	m := Message{Level: "err", Title: "Deploy failed: app.example.com", Body: "Error: exit 3", Detail: "the log", Link: "https://p/jobs/1", Server: "srv1"}
	if err := Send(context.Background(), c, m); err != nil {
		t.Fatal(err)
	}
	var s string
	select {
	case s = <-got:
	case <-time.After(5 * time.Second):
		t.Fatal("no mail")
	}
	for _, want := range []string{"AUTH |user|pw", "MAIL FROM:<skiff@example.com>", "RCPT TO:<me@example.com>", "Subject: [srv1] Deploy failed: app.example.com", "Error: exit 3", "the log", "Open in Skiff: https://p/jobs/1"} {
		if !strings.Contains(s, want) {
			t.Errorf("mail lacks %q:\n%s", want, s)
		}
	}
	_ = strconv.Itoa
}

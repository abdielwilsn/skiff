package laravel

import (
	"bytes"
	"context"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"skiff/internal/store"
)

func TestCronCalendar(t *testing.T) {
	for in, want := range map[string]string{
		"*/5 * * * *":      "*-*-* *:0/5:00",
		"0 3 * * *":        "*-*-* 3:0:00",
		"30 9 * * 1-5":     "Mon..Fri *-*-* 9:30:00",
		"0 0 1 * *":        "*-*-1 0:0:00",
		"15 2,14 * * 0":    "Sun *-*-* 2,14:15:00",
		"0 0 * 1,7 *":      "*-1,7-* 0:0:00",
		"@daily":           "daily",
		"  @Hourly ":       "hourly",
		"0 22 * * sat-sun": "Sat..Sun *-*-* 22:0:00",
	} {
		got, err := CronCalendar(in)
		if err != nil || got != want {
			t.Errorf("CronCalendar(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "* * * *", "60 * * * *", "* 24 * * *", "* * 0 * *", "* * * 13 *", "1-5/2 * * * *", "* * * * */2", "x * * * *", "5-1 * * * *", "; rm -rf / * * * *"} {
		if _, err := CronCalendar(bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestCronUnits(t *testing.T) {
	rec := &recorder{}
	site := store.Site{Domain: "app.example.com", Kind: store.KindNode, NodeVersion: "24",
		Crons: []store.Cron{{Name: "sitemap", Schedule: "0 3 * * *", Command: "node sitemap.js"}}}
	if err := (&Deployer{Exec: rec}).ApplyCrons(context.Background(), &bytes.Buffer{}, site); err != nil {
		t.Fatal(err)
	}
	s := rec.scripts[0]
	for _, want := range []string{"CAL='*-*-* 3:0:00'", "Type=oneshot", "OnCalendar=$CAL", "exec node sitemap.js", "env-exec $SITE/shared/.env", "systemd-analyze calendar"} {
		if !strings.Contains(s, want) {
			t.Errorf("cron script lacks %q", want)
		}
	}
}

func TestProtect(t *testing.T) {
	if _, err := ParseAllowIPs("1.2.3.4, 10.0.0.0/8 2001:db8::/32"); err != nil {
		t.Error(err)
	}
	for _, bad := range []string{"1.2.3", "example.com", "10.0.0.0/33", "1.2.3.4; deny all"} {
		if _, err := ParseAllowIPs(bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	site := store.Site{Domain: "staging.example.com", Protect: &store.Protect{Username: "team", Hash: "$2a$10$abc", AllowIPs: []string{"203.0.113.7"}}}
	b := protectBlock(site)
	for _, want := range []string{"if ($skiff_allow_staging_example_com) { set $skiff_auth off; }", "acme-challenge", "auth_basic $skiff_auth;", "auth_basic_user_file /etc/nginx/skiff-auth/staging.example.com;"} {
		if !strings.Contains(b, want) {
			t.Errorf("block lacks %q:\n%s", want, b)
		}
	}
	a := allowConfig(site)
	for _, want := range []string{"geo $skiff_allow_staging_example_com", "127.0.0.1 1;", "203.0.113.7 1;"} {
		if !strings.Contains(a, want) {
			t.Errorf("geo lacks %q", want)
		}
	}
	rec := &recorder{}
	if err := (&Deployer{Exec: rec}).ApplyProtect(context.Background(), &bytes.Buffer{}, site); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.Join(rec.scripts, "\n"), "$2a$10$abc") {
		t.Error("the hash went into a script instead of the environment")
	}
	site.Protect.Username = "bad user:x"
	if err := (&Deployer{Exec: &recorder{}}).ApplyProtect(context.Background(), &bytes.Buffer{}, site); err == nil {
		t.Error("unsafe username accepted")
	}
}

func TestParseTimings(t *testing.T) {
	now := time.Now().Unix() / 3600
	out := strings.Join([]string{
		"logging", "n 10", "st 2xx 9", "st 5xx 1",
		"ms 20 5", "ms 40 3", "ms 900 2",
		"u 6 300 90 0 /", "u 3 2700 1000 1 /posts/:id", "u 1 20 20 0 /about us",
		"h " + strconv.FormatInt(now, 10) + " 10 3300 1",
	}, "\n")
	tm := parseTimings(Timings{Status: map[string]int{}}, out, 24*time.Hour)
	if !tm.Logging || tm.Requests != 10 || tm.P50 != 20*time.Millisecond || tm.P95 != 900*time.Millisecond {
		t.Errorf("summary = %+v", tm)
	}
	if len(tm.Slowest) != 2 || tm.Slowest[0].Path != "/posts/:id" || tm.Slowest[0].Avg != 900*time.Millisecond || tm.Slowest[0].Errors != 1 {
		t.Errorf("slowest = %+v", tm.Slowest)
	}
	if tm.Busiest[0].Path != "/" || tm.Busiest[2].Path != "/about us" {
		t.Errorf("busiest = %+v", tm.Busiest)
	}
	if len(tm.Hours) != 24 || tm.Hours[23].Requests != 10 || tm.Hours[23].Avg != 330*time.Millisecond {
		t.Errorf("hours: %d, last %+v", len(tm.Hours), tm.Hours[len(tm.Hours)-1])
	}
}

func TestTimingAwkOnRealLines(t *testing.T) {
	if _, err := exec.LookPath("awk"); err != nil {
		t.Skip("no awk")
	}
	now := time.Now().Unix()
	log := strings.Join([]string{
		strconv.FormatInt(now-90000, 10) + ".1 200 0.500 10 GET /old",
		strconv.FormatInt(now, 10) + ".1 200 0.000 10 GET /",
		strconv.FormatInt(now, 10) + ".2 200 0.000 10 GET /?ref=x",
		strconv.FormatInt(now, 10) + ".3 200 0.000 10 GET /",
		strconv.FormatInt(now, 10) + ".4 502 1.200 10 POST /orders/123/pay",
		strconv.FormatInt(now, 10) + ".5 200 0.010 10 GET /app.js",
	}, "\n") + "\n"
	cmd := exec.Command("awk", "-v", "since="+strconv.FormatInt(now-86400, 10), timingAwk)
	cmd.Stdin = strings.NewReader(log)
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	tm := parseTimings(Timings{Status: map[string]int{}}, string(out), 24*time.Hour)
	if tm.Requests != 4 || tm.Status["5xx"] != 1 {
		t.Errorf("requests %d, status %v\n%s", tm.Requests, tm.Status, out)
	}
	if len(tm.Busiest) != 2 || tm.Busiest[0].Path != "/" || tm.Busiest[0].Requests != 3 || tm.Busiest[1].Path != "/orders/:id/pay" || tm.Busiest[1].Errors != 1 {
		t.Errorf("busiest = %+v\n%s", tm.Busiest, out)
	}
}

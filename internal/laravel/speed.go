package laravel

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"time"

	"skiff/internal/executor"
	"skiff/internal/shell"
	"skiff/internal/store"
)

// Response times. Nginx logs every page request of a site (not static
// files) with how long it took, to /var/log/nginx/skiff-<domain>.timing.log,
// rotated with Nginx's other logs. The Speed page summarizes the last 24
// hours from it: typical and slowest response times, errors, and the slowest
// pages.

const timingConfPath = "/etc/nginx/conf.d/skiff-timing.conf"

const (
	timingBegin = "# skiff:timing begin (managed by Skiff)"
	timingEnd   = "# skiff:timing end"
)

// TimingLog is where a site's response times are logged.
func TimingLog(domain string) string { return "/var/log/nginx/skiff-" + domain + ".timing.log" }

func timingBlock(site store.Site) string {
	return fmt.Sprintf(`    %s
    access_log /var/log/nginx/access.log;
    access_log %s skiff_timed;
    %s
`, timingBegin, TimingLog(site.Domain), timingEnd)
}

const timingConf = `if [ -d /etc/nginx/conf.d ] && [ ! -f ` + timingConfPath + ` ]; then
    printf '%s\n' '# Managed by Skiff: one line per request with how long it took (Speed page).' \
        "log_format skiff_timed '\$msec \$status \$request_time \$body_bytes_sent \$request_method \$request_uri';" > ` + timingConfPath + `
    if ! nginx -t >/dev/null 2>&1; then rm -f ` + timingConfPath + `; echo "Nginx didn't accept the timing log format." >&2; exit 1; fi
fi`

// timingLog makes Nginx log the site's response times (see above).
func (d *Deployer) timingLog(ctx context.Context, w io.Writer, site store.Site) error {
	if err := checkDomainPath(site.Domain); err != nil {
		return err
	}
	if err := d.run(ctx, io.Discard, timingConf, executor.Options{}); err != nil {
		return err
	}
	return d.setNginxBlock(ctx, w, NginxConfigPath(site.Domain), timingBegin, timingEnd, timingBlock(site), "response-time logging")
}

// EnableTiming starts logging a site's response times now (otherwise the
// next deploy does).
func (d *Deployer) EnableTiming(ctx context.Context, w io.Writer, site store.Site) error {
	step(w, "Logging response times for %s", site.Domain)
	if err := d.timingLog(ctx, w, site); err != nil {
		return err
	}
	fmt.Fprintf(w, "Requests are logged to %s from now on.\n", TimingLog(site.Domain))
	return nil
}

// PageTime is one page's (path's) response times.
type PageTime struct {
	Path     string
	Requests int
	Avg, Max time.Duration
	Errors   int // 5xx
}

// HourTime is one hour's traffic.
type HourTime struct {
	Start    time.Time
	Requests int
	Avg      time.Duration
	Errors   int
}

// Timings summarizes a site's page requests over a period.
type Timings struct {
	Logging  bool // the site's config logs response times
	Requests int
	P50, P95 time.Duration
	Status   map[string]int // "2xx", "3xx", "4xx", "5xx"
	Slowest  []PageTime     // by average, pages with at least 3 requests
	Busiest  []PageTime     // by requests
	Hours    []HourTime     // oldest first
}

// timingAwk summarizes timing log lines newer than since.
const timingAwk = `$1 >= since && NF >= 6 {
    u = $6; for (i = 7; i <= NF; i++) u = u " " $i
    sub(/\?.*/, "", u)
    if (u ~ /\.(css|js|mjs|map|png|jpe?g|gif|svg|webp|avif|ico|woff2?|ttf|otf|eot|txt|xml)$/) next
    gsub(/\/[0-9]+/, "/:id", u); gsub(/\/[0-9a-fA-F-][0-9a-fA-F-][0-9a-fA-F-][0-9a-fA-F-][0-9a-fA-F-][0-9a-fA-F-][0-9a-fA-F-][0-9a-fA-F-][0-9a-fA-F-][0-9a-fA-F-][0-9a-fA-F-][0-9a-fA-F-][0-9a-fA-F-][0-9a-fA-F-][0-9a-fA-F-][0-9a-fA-F-]+/, "/:id", u)
    ms = int($3 * 1000)
    n++; hist[ms]++; st[substr($2, 1, 1) "xx"]++
    c[u]++; s[u] += ms; if (ms > mx[u]) mx[u] = ms; if ($2 >= 500) e[u]++
    h = int($1 / 3600); hc[h]++; hs[h] += ms; if ($2 >= 500) he[h]++
}
END {
    print "n", n + 0
    for (k in st) print "st", k, st[k]
    for (k in hist) print "ms", k, hist[k]
    for (k in c) print "u", c[k], s[k] + 0, mx[k] + 0, e[k] + 0, k
    for (k in hc) print "h", k, hc[k], hs[k] + 0, he[k] + 0
}`

// Timings reads the last period of the site's timing log.
func (d *Deployer) Timings(ctx context.Context, site store.Site, period time.Duration) (Timings, error) {
	t := Timings{Status: map[string]int{}}
	since := time.Now().Add(-period).Unix()
	script := fmt.Sprintf(`grep -qF %[1]s %[2]s 2>/dev/null && echo logging
LOG=%[3]s
for f in "$LOG.1" "$LOG"; do [ -f "$f" ] && cat "$f"; done | awk -v since=%[4]d "$SKIFF_AWK"`, shell.Quote(timingBegin), shell.Quote(NginxConfigPath(site.Domain)), shell.Quote(TimingLog(site.Domain)), since)
	var out bytes.Buffer
	if err := d.Exec.Run(ctx, script, executor.Options{Env: []string{"SKIFF_AWK=" + timingAwk}}, &out); err != nil {
		return t, err
	}
	return parseTimings(t, out.String(), period), nil
}

func parseTimings(t Timings, out string, period time.Duration) Timings {
	type bucket struct{ ms, n int }
	var hist []bucket
	var pages []PageTime
	hours := map[int64]HourTime{}
	ms := func(n int) time.Duration { return time.Duration(n) * time.Millisecond }
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) == 0 {
			continue
		}
		atoi := func(i int) int {
			if i >= len(f) {
				return 0
			}
			n, _ := strconv.Atoi(f[i])
			return n
		}
		switch f[0] {
		case "logging":
			t.Logging = true
		case "n":
			t.Requests = atoi(1)
		case "st":
			if len(f) == 3 {
				t.Status[f[1]] = atoi(2)
			}
		case "ms":
			hist = append(hist, bucket{atoi(1), atoi(2)})
		case "u":
			n := atoi(1)
			if len(f) < 6 || n == 0 {
				continue
			}
			pages = append(pages, PageTime{Path: strings.Join(f[5:], " "), Requests: n, Avg: ms(atoi(2) / n), Max: ms(atoi(3)), Errors: atoi(4)})
		case "h":
			h, _ := strconv.ParseInt(f[1], 10, 64)
			if n := atoi(2); n > 0 {
				hours[h] = HourTime{Start: time.Unix(h*3600, 0), Requests: n, Avg: ms(atoi(3) / n), Errors: atoi(4)}
			}
		}
	}
	sort.Slice(hist, func(i, j int) bool { return hist[i].ms < hist[j].ms })
	pct := func(p float64) time.Duration {
		want := int(float64(t.Requests)*p + 0.999)
		seen := 0
		for _, b := range hist {
			seen += b.n
			if seen >= want {
				return ms(b.ms)
			}
		}
		return 0
	}
	if t.Requests > 0 {
		t.P50, t.P95 = pct(0.5), pct(0.95)
	}
	for _, p := range pages {
		if p.Requests >= 3 {
			t.Slowest = append(t.Slowest, p)
		}
	}
	sort.Slice(t.Slowest, func(i, j int) bool { return t.Slowest[i].Avg > t.Slowest[j].Avg })
	if len(t.Slowest) > 10 {
		t.Slowest = t.Slowest[:10]
	}
	t.Busiest = pages
	sort.Slice(t.Busiest, func(i, j int) bool { return t.Busiest[i].Requests > t.Busiest[j].Requests })
	if len(t.Busiest) > 10 {
		t.Busiest = t.Busiest[:10]
	}
	// Every hour of the period, empty ones included, so the chart is to scale.
	now := time.Now().Unix() / 3600
	for h := now - int64(period/time.Hour) + 1; h <= now; h++ {
		ht, ok := hours[h]
		if !ok {
			ht = HourTime{Start: time.Unix(h*3600, 0)}
		}
		t.Hours = append(t.Hours, ht)
	}
	return t
}

package web

import (
	"compress/gzip"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"skiff/internal/laravel"
	"skiff/internal/store"
)

// Speed insights: how fast a site answers real visitors (from Nginx's
// timing log) and an on-demand test from the server itself, with advice.

// SpeedResult is one speed test.
type SpeedResult struct {
	At        time.Time
	URL       string
	Status    int
	Redirects []string
	Runs      int
	TTFB      time.Duration // median time to first byte
	TTFBMin   time.Duration
	TTFBMax   time.Duration
	Connect   time.Duration // TCP + TLS, median
	Total     time.Duration // median, whole HTML
	HTMLSize  int64         // bytes on the wire
	HTMLRaw   int64         // after decompression
	Encoding  string        // Content-Encoding of the HTML
	Protocol  string        // HTTP/1.1, HTTP/2.0
	Assets    []AssetCheck
	Weight    int64 // HTML + assets, on the wire
	Advice    []Advice
	Error     string
	Measured  string // where it was measured from
}

// AssetCheck is one file the page loads.
type AssetCheck struct {
	Path     string
	Type     string
	Status   int
	Size     int64 // on the wire
	Encoding string
	MaxAge   time.Duration // how long browsers may keep it; 0 = must check back
}

// Advice is one suggestion; Level is "err", "warn" or "ok".
type Advice struct {
	Level, Title, Body string
	Link               string // panel page that fixes it
}

func speedKey(siteID int64) string { return "speed_" + strconv.FormatInt(siteID, 10) }

func (s *Server) lastSpeed(siteID int64) *SpeedResult {
	v, _ := s.st.Setting(speedKey(siteID))
	if v == "" {
		return nil
	}
	var r SpeedResult
	if json.Unmarshal([]byte(v), &r) != nil {
		return nil
	}
	return &r
}

// localClient makes requests for site's domain to this server's Nginx,
// whatever the domain's DNS says, so the test measures the server itself.
func localClient(timeout time.Duration) *http.Client {
	dial := &net.Dialer{Timeout: 5 * time.Second}
	tr := &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			_, port, _ := net.SplitHostPort(addr)
			return dial.DialContext(ctx, network, net.JoinHostPort("127.0.0.1", port))
		},
		TLSClientConfig:    &tls.Config{InsecureSkipVerify: true}, // timing, not trust: the domain may not resolve here
		ForceAttemptHTTP2:  true,
		DisableKeepAlives:  true,
		DisableCompression: true, // ask for gzip ourselves, to see what's sent
	}
	return &http.Client{Timeout: timeout, Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

type timed struct {
	resp            *http.Response
	body            []byte
	ttfb, conn, all time.Duration
}

func fetch(ctx context.Context, c *http.Client, u string) (timed, error) {
	var t timed
	var start, connStart, tlsDone, connDone time.Time
	trace := &httptrace.ClientTrace{
		ConnectStart:         func(string, string) { connStart = time.Now() },
		ConnectDone:          func(string, string, error) { connDone = time.Now() },
		TLSHandshakeDone:     func(tls.ConnectionState, error) { tlsDone = time.Now() },
		GotFirstResponseByte: func() { t.ttfb = time.Since(start) },
	}
	req, err := http.NewRequestWithContext(httptrace.WithClientTrace(ctx, trace), http.MethodGet, u, nil)
	if err != nil {
		return t, err
	}
	req.Header.Set("Accept-Encoding", "gzip")
	req.Header.Set("User-Agent", "Skiff speed test")
	req.Header.Set("Accept", "text/html,*/*")
	start = time.Now()
	resp, err := c.Do(req)
	if err != nil {
		return t, err
	}
	defer resp.Body.Close()
	t.body, err = io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	t.all = time.Since(start)
	end := connDone
	if !tlsDone.IsZero() {
		end = tlsDone
	}
	if !connStart.IsZero() && !end.IsZero() {
		t.conn = end.Sub(connStart)
	}
	t.resp = resp
	return t, err
}

var assetRe = regexp.MustCompile(`(?i)<(?:script|img|link|source)\b[^>]*?\b(?:src|href|srcset)\s*=\s*["']([^"'\s,]+)`)
var assetExtRe = regexp.MustCompile(`(?i)\.(css|js|mjs|png|jpe?g|gif|webp|avif|svg|woff2?|ttf|ico)(\?|$)`)

func median(ds []time.Duration) time.Duration {
	if len(ds) == 0 {
		return 0
	}
	c := append([]time.Duration(nil), ds...)
	sort.Slice(c, func(i, j int) bool { return c[i] < c[j] })
	return c[len(c)/2]
}

func maxAge(h http.Header) time.Duration {
	cc := strings.ToLower(h.Get("Cache-Control"))
	if strings.Contains(cc, "no-store") || strings.Contains(cc, "no-cache") {
		return 0
	}
	if i := strings.Index(cc, "max-age="); i >= 0 {
		v := cc[i+8:]
		if j := strings.IndexAny(v, ", "); j >= 0 {
			v = v[:j]
		}
		if n, err := strconv.Atoi(v); err == nil {
			return time.Duration(n) * time.Second
		}
	}
	if e, err := http.ParseTime(h.Get("Expires")); err == nil && e.After(time.Now()) {
		return time.Until(e).Round(time.Hour)
	}
	return 0
}

// runSpeedTest loads path on the site five times, then each file it loads.
func (s *Server) runSpeedTest(ctx context.Context, site store.Site, path string) SpeedResult {
	res := SpeedResult{At: time.Now(), Measured: "this server, to its own Nginx (your visitors' network adds to these times)"}
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	u := site.Scheme() + "://" + site.Domain + path
	res.URL = u
	c := localClient(20 * time.Second)
	// Follow redirects within the site (to /login, say) and report them.
	var first timed
	var err error
	for i := 0; i < 5; i++ {
		first, err = fetch(ctx, c, u)
		if err != nil {
			res.Error = "The site didn't answer: " + err.Error()
			return res
		}
		loc := first.resp.Header.Get("Location")
		if first.resp.StatusCode < 300 || first.resp.StatusCode >= 400 || loc == "" {
			break
		}
		next, perr := url.Parse(loc)
		if perr != nil {
			break
		}
		next = first.resp.Request.URL.ResolveReference(next)
		if next.Hostname() != site.Domain && !slicesContains(site.AllDomains(), next.Hostname()) {
			res.Redirects = append(res.Redirects, next.String()+" (another site; not followed)")
			break
		}
		res.Redirects = append(res.Redirects, next.String())
		u = next.String()
	}
	res.URL = u
	var ttfbs, conns, totals []time.Duration
	runs := []timed{first}
	for i := 0; i < 4; i++ {
		t, err := fetch(ctx, c, u)
		if err != nil {
			continue
		}
		runs = append(runs, t)
	}
	for _, t := range runs {
		ttfbs, conns, totals = append(ttfbs, t.ttfb), append(conns, t.conn), append(totals, t.all)
	}
	res.Runs = len(runs)
	res.TTFB, res.Connect, res.Total = median(ttfbs), median(conns), median(totals)
	sorted := append([]time.Duration(nil), ttfbs...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	res.TTFBMin, res.TTFBMax = sorted[0], sorted[len(sorted)-1]
	res.Status = first.resp.StatusCode
	res.Protocol = first.resp.Proto
	res.Encoding = first.resp.Header.Get("Content-Encoding")
	res.HTMLSize = int64(len(first.body))
	html := first.body
	if res.Encoding == "gzip" {
		if zr, err := gzip.NewReader(strings.NewReader(string(first.body))); err == nil {
			if b, err := io.ReadAll(io.LimitReader(zr, 32<<20)); err == nil {
				html = b
			}
		}
	}
	res.HTMLRaw = int64(len(html))
	res.Weight = res.HTMLSize

	// The files the page loads, on this site.
	base := first.resp.Request.URL
	seen := map[string]bool{}
	for _, m := range assetRe.FindAllSubmatch(html, -1) {
		ref, err := url.Parse(string(m[1]))
		if err != nil {
			continue
		}
		abs := base.ResolveReference(ref)
		if (abs.Hostname() != site.Domain && !slicesContains(site.AllDomains(), abs.Hostname())) || !assetExtRe.MatchString(abs.Path) || seen[abs.Path] {
			continue
		}
		seen[abs.Path] = true
		if len(res.Assets) >= 30 {
			break
		}
		t, err := fetch(ctx, c, abs.String())
		if err != nil {
			continue
		}
		a := AssetCheck{Path: abs.Path, Status: t.resp.StatusCode, Size: int64(len(t.body)), Encoding: t.resp.Header.Get("Content-Encoding"), MaxAge: maxAge(t.resp.Header)}
		a.Type = strings.TrimPrefix(strings.ToLower(assetExtRe.FindStringSubmatch(abs.Path)[1]), ".")
		res.Assets = append(res.Assets, a)
		res.Weight += a.Size
	}
	return res
}

func slicesContains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

func (s *Server) speedAdvice(ctx context.Context, site store.Site, r SpeedResult, t *laravel.Timings) []Advice {
	var out []Advice
	if r.Error != "" {
		return out
	}
	url := s.siteURL(site)
	switch {
	case r.Status == http.StatusUnauthorized && site.Protect != nil:
		out = append(out, Advice{"warn", "The page asked for a password", "The test measured the password prompt. Skiff lets this server past it from the next deploy; deploy once and test again.", url + "/settings#protect"})
	case r.Status >= 500:
		out = append(out, Advice{"err", fmt.Sprintf("The page answered with an error (%d)", r.Status), "Look at the site's Logs for the cause; error pages are often fast, so the times below may not mean much.", url + "/logs"})
	}
	// Server response time.
	switch {
	case r.TTFB > 800*time.Millisecond:
		out = append(out, Advice{"err", fmt.Sprintf("The server takes %s to start answering", humanMs(r.TTFB)), "Visitors wait at least this long before anything shows. Aim for under 200 ms.", ""})
	case r.TTFB > 200*time.Millisecond:
		out = append(out, Advice{"warn", fmt.Sprintf("The server takes %s to start answering", humanMs(r.TTFB)), "That's fine, but under 200 ms feels instant.", ""})
	default:
		out = append(out, Advice{"ok", fmt.Sprintf("The server answers in %s", humanMs(r.TTFB)), "", ""})
	}
	if r.TTFB > 200*time.Millisecond && site.IsLaravel() {
		if env, err := s.deployer.ReadEnv(ctx, site); err == nil {
			if v := envKeys(env)["APP_DEBUG"]; strings.EqualFold(strings.Trim(v, `"'`), "true") {
				out = append(out, Advice{"err", "APP_DEBUG is on", "Debug mode makes every request slower and shows error details to visitors. Set APP_DEBUG=false.", url + "/env"})
			}
			if d := strings.Trim(envKeys(env)["CACHE_STORE"], `"'`); (d == "" || d == "database" || d == "file") && !site.Redis {
				out = append(out, Advice{"warn", "The cache and sessions use the database or files", "Redis keeps them in memory, which is much faster. Install Redis and press Use Redis on the Overview.", url})
			}
		}
		if !laravel.OPcacheFrozen() {
			out = append(out, Advice{"warn", "PHP checks every file for changes on each request", "Turn on OPcache's \"don't check files\" on the Server page: safe with Skiff, which reloads PHP on each deploy.", "/server#performance"})
		}
		if !site.Octane {
			out = append(out, Advice{"warn", "Every request boots Laravel from scratch", "Laravel Octane keeps the app in memory, often making requests 2–5× faster. Check its list first.", url + "/processes#octane"})
		}
		if t != nil && len(t.Slowest) > 0 {
			out = append(out, Advice{"warn", "Start with the slowest pages", fmt.Sprintf("%s takes %s on average. Slow pages are usually a missing database index or many queries per page (N+1); Laravel's query log or Debugbar on staging shows them.", t.Slowest[0].Path, humanMs(t.Slowest[0].Avg)), ""})
		}
	}
	if r.TTFB > 200*time.Millisecond && site.HasApp() {
		out = append(out, Advice{"warn", "The app server is slow to answer", "Check its own logs for slow database queries or external calls, and that it runs in production mode with enough workers.", url + "/logs"})
	}
	// Compression.
	if r.HTMLRaw > 1024 && r.Encoding == "" {
		out = append(out, Advice{"warn", "The page isn't compressed", fmt.Sprintf("It's sent as %s; gzip would make it a fraction of that. Skiff turns gzip on for Nginx; restart the panel if this server predates it.", humanBytes(r.HTMLSize)), ""})
	}
	var uncompressed, uncached, heavy []string
	for _, a := range r.Assets {
		text := a.Type == "css" || a.Type == "js" || a.Type == "mjs" || a.Type == "svg"
		if text && a.Encoding == "" && a.Size > 1024 {
			uncompressed = append(uncompressed, a.Path)
		}
		if a.Status == 200 && a.MaxAge < 7*24*time.Hour {
			uncached = append(uncached, a.Path)
		}
		if !text && a.Type != "woff" && a.Type != "woff2" && a.Size > 300<<10 {
			heavy = append(heavy, fmt.Sprintf("%s (%s)", a.Path, humanBytes(a.Size)))
		}
	}
	if len(uncompressed) > 0 {
		out = append(out, Advice{"warn", fmt.Sprintf("%d CSS or JavaScript file(s) aren't compressed", len(uncompressed)), strings.Join(firstN(uncompressed, 3), ", "), ""})
	}
	if len(uncached) > 0 {
		body := "Browsers download them again on every visit: " + strings.Join(firstN(uncached, 3), ", ") + "."
		if site.IsLaravel() {
			body += " Skiff caches Vite's /build/ for a year; files elsewhere in public/ aren't."
		}
		out = append(out, Advice{"warn", fmt.Sprintf("%d file(s) aren't cached by browsers for long", len(uncached)), body, ""})
	} else if len(r.Assets) > 0 {
		out = append(out, Advice{"ok", "Browsers keep the page's files", fmt.Sprintf("All %d files can be cached for at least a week.", len(r.Assets)), ""})
	}
	if len(heavy) > 0 {
		out = append(out, Advice{"warn", fmt.Sprintf("%d large image(s)", len(heavy)), strings.Join(firstN(heavy, 3), ", ") + ". Resize them to the size they're shown at and use WebP or AVIF.", ""})
	}
	switch {
	case r.Weight > 3<<20:
		out = append(out, Advice{"warn", "The page is heavy", fmt.Sprintf("%s in all; on a phone over 4G that's several seconds.", humanBytes(r.Weight)), ""})
	case r.Weight > 0:
		out = append(out, Advice{"ok", "Page weight " + humanBytes(r.Weight), fmt.Sprintf("HTML and %d files, as sent.", len(r.Assets)), ""})
	}
	if site.HTTPS && r.Protocol == "HTTP/1.1" {
		out = append(out, Advice{"warn", "HTTPS uses HTTP/1.1", "HTTP/2 loads a page's files over one connection, in parallel. Add http2 on; to the site's 443 server block (Nginx 1.25.1 or newer), or ssl http2 to its listen line.", ""})
	}
	if t != nil && t.Requests > 0 {
		if e := t.Status["5xx"]; e > 0 {
			out = append(out, Advice{"err", fmt.Sprintf("%d requests failed with a server error in the last day", e), "See which pages below, and the site's Logs for why.", url + "/logs"})
		}
	}
	return out
}

func firstN(list []string, n int) []string {
	if len(list) <= n {
		return list
	}
	return append(list[:n:n], fmt.Sprintf("and %d more", len(list)-n))
}

func humanMs(d time.Duration) string {
	if d >= time.Second {
		return fmt.Sprintf("%.1f s", d.Seconds())
	}
	return fmt.Sprintf("%d ms", d.Milliseconds())
}

// ---- page -------------------------------------------------------------------------

type speedBar struct {
	X, Y, W, H float64
	Label      string
}

type speedData struct {
	siteData
	Timings    *laravel.Timings
	TimingsErr string
	Bars       []speedBar
	BarMax     time.Duration
	Test       *SpeedResult
	Path       string
	DryRun     bool
}

func (s *Server) siteSpeedPage(w http.ResponseWriter, r *http.Request, sess store.Session) {
	site, ok := s.siteFromPath(w, r)
	if !ok {
		return
	}
	d := speedData{siteData: s.siteBase(site), Test: s.lastSpeed(site.ID), Path: "/", DryRun: s.cfg.DryRun}
	if d.Test != nil {
		if u, err := url.Parse(d.Test.URL); err == nil && u.Path != "" {
			d.Path = u.Path
		}
	}
	if site.DeployedAt != nil && !s.cfg.DryRun {
		ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
		t, err := s.deployer.Timings(ctx, site, 24*time.Hour)
		cancel()
		if err != nil {
			d.TimingsErr = "Couldn't read the response-time log: " + err.Error()
		} else {
			d.Timings = &t
			d.Bars, d.BarMax = speedBars(t.Hours)
		}
	}
	s.render(w, r, "site_speed", http.StatusOK, sitePageFor(sess, site, "speed", "Speed", d))
}

// speedBars draws each hour's average response time as a bar.
func speedBars(hours []laravel.HourTime) ([]speedBar, time.Duration) {
	var max time.Duration
	for _, h := range hours {
		if h.Avg > max {
			max = h.Avg
		}
	}
	if max < 50*time.Millisecond {
		max = 50 * time.Millisecond
	}
	const w, top, bottom = 640.0, 6.0, 120.0
	n := float64(len(hours))
	if n == 0 {
		return nil, max
	}
	slot := w / n
	var bars []speedBar
	for i, h := range hours {
		hgt := 0.0
		if h.Requests > 0 {
			hgt = float64(h.Avg) / float64(max) * (bottom - top)
			if hgt < 2 {
				hgt = 2
			}
		}
		label := fmt.Sprintf("%s · no requests", h.Start.Format("15:04"))
		if h.Requests > 0 {
			label = fmt.Sprintf("%s · %d requests · %s average", h.Start.Format("15:04"), h.Requests, humanMs(h.Avg))
			if h.Errors > 0 {
				label += fmt.Sprintf(" · %d errors", h.Errors)
			}
		}
		bars = append(bars, speedBar{X: float64(i)*slot + 1, Y: bottom - hgt, W: slot - 2, H: hgt, Label: label})
	}
	return bars, max
}

func (s *Server) speedTest(w http.ResponseWriter, r *http.Request, _ store.Session) {
	site, ok := s.siteFromPath(w, r)
	if !ok {
		return
	}
	back := s.siteURL(site) + "/speed"
	if site.DeployedAt == nil || s.cfg.DryRun {
		setFlash(w, "err", "Deploy the site first.")
		redirect(w, r, back)
		return
	}
	path := strings.TrimSpace(r.FormValue("path"))
	if path == "" {
		path = "/"
	}
	if p, err := url.Parse(path); err != nil || p.Host != "" || p.Scheme != "" || !strings.HasPrefix(p.Path, "/") || strings.ContainsAny(path, " \t\r\n") {
		setFlash(w, "err", "Enter a path on the site, like / or /pricing.")
		redirect(w, r, back)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 90*time.Second)
	defer cancel()
	res := s.runSpeedTest(ctx, site, path)
	tctx, tcancel := context.WithTimeout(ctx, 15*time.Second)
	t, terr := s.deployer.Timings(tctx, site, 24*time.Hour)
	tcancel()
	var tp *laravel.Timings
	if terr == nil {
		tp = &t
	}
	res.Advice = s.speedAdvice(ctx, site, res, tp)
	if b, err := json.Marshal(res); err == nil {
		_ = s.st.SetSetting(speedKey(site.ID), string(b))
	}
	redirect(w, r, back+"#test")
}

func (s *Server) speedLogging(w http.ResponseWriter, r *http.Request, _ store.Session) {
	site, ok := s.siteFromPath(w, r)
	if !ok {
		return
	}
	s.enqueueSiteJob(w, r, site, "speed", "Log response times for "+site.Domain, func(ctx context.Context, log io.Writer, cur store.Site) error {
		return s.deployer.EnableTiming(ctx, log, cur)
	})
}

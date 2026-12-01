package web

import (
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"skiff/internal/laravel"
	"skiff/internal/store"
)

// What makes a site's pages feel like that site: its own icon, the commit
// that's live, and how it's doing right now.

// ---- site icons ---------------------------------------------------------------

type siteIcon struct {
	data []byte
	typ  string
	at   time.Time
}

// overviewCache keeps sites' icons and recent timings, per panel.
type overviewCache struct {
	mu      sync.Mutex
	icons   map[int64]siteIcon
	timings map[int64]cachedTimings
}

type cachedTimings struct {
	t  laravel.Timings
	at time.Time
}

var (
	iconLink = regexp.MustCompile(`(?is)<link\b[^>]*\brel\s*=\s*["'][^"']*\bicon\b[^"']*["'][^>]*>`)
	iconHref = regexp.MustCompile(`(?is)\bhref\s*=\s*["']([^"']+)["']`)
)

// siteIconHandler serves the site's favicon, fetched from the site through
// this server's Nginx and kept for an hour; 404 when it has none (the page
// shows the site's initial instead).
func (s *Server) siteIconHandler(w http.ResponseWriter, r *http.Request, _ store.Session) {
	site, ok := s.siteFromPath(w, r)
	if !ok {
		return
	}
	s.ovc.mu.Lock()
	ic, cached := s.ovc.icons[site.ID]
	s.ovc.mu.Unlock()
	if !cached || time.Since(ic.at) > time.Hour {
		ctx, cancel := context.WithTimeout(r.Context(), 6*time.Second)
		ic = s.fetchIcon(ctx, site)
		cancel()
		s.ovc.mu.Lock()
		if s.ovc.icons == nil {
			s.ovc.icons = map[int64]siteIcon{}
		}
		s.ovc.icons[site.ID] = ic
		s.ovc.mu.Unlock()
	}
	if len(ic.data) == 0 {
		w.Header().Set("Cache-Control", "private, max-age=600")
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", ic.typ)
	w.Header().Set("Cache-Control", "private, max-age=3600")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'")
	_, _ = w.Write(ic.data)
}

func (s *Server) fetchIcon(ctx context.Context, site store.Site) siteIcon {
	out := siteIcon{at: time.Now()}
	if site.DeployedAt == nil || s.cfg.DryRun {
		return out
	}
	c := localClient(5 * time.Second)
	base, _ := url.Parse(site.Scheme() + "://" + site.Domain + "/")
	candidates := []string{}
	if t, err := fetch(ctx, c, base.String()); err == nil && t.resp.StatusCode == 200 {
		body := t.body
		if t.resp.Header.Get("Content-Encoding") == "gzip" {
			body = gunzip(body)
		}
		for _, tag := range iconLink.FindAll(body, 5) {
			if m := iconHref.FindSubmatch(tag); m != nil {
				if ref, err := url.Parse(string(m[1])); err == nil {
					candidates = append(candidates, base.ResolveReference(ref).String())
				}
			}
		}
	}
	candidates = append(candidates, base.ResolveReference(&url.URL{Path: "/favicon.ico"}).String())
	for _, u := range candidates {
		ref, _ := url.Parse(u)
		if ref == nil || (ref.Hostname() != site.Domain && !slicesContains(site.AllDomains(), ref.Hostname())) {
			continue // only icons on the site itself
		}
		t, err := fetch(ctx, c, u)
		if err != nil || t.resp.StatusCode != 200 || len(t.body) == 0 || len(t.body) > 200<<10 {
			continue
		}
		body := t.body
		if t.resp.Header.Get("Content-Encoding") == "gzip" {
			body = gunzip(body)
		}
		typ := http.DetectContentType(body)
		if strings.HasSuffix(ref.Path, ".svg") || strings.Contains(t.resp.Header.Get("Content-Type"), "svg") {
			typ = "image/svg+xml"
		}
		if !strings.HasPrefix(typ, "image/") {
			continue
		}
		out.data, out.typ = body, typ
		return out
	}
	return out
}

func gunzip(b []byte) []byte {
	zr, err := newGzipReader(b)
	if err != nil {
		return b
	}
	out, err := io.ReadAll(io.LimitReader(zr, 4<<20))
	if err != nil {
		return b
	}
	return out
}

// ---- the last 24 hours, cached ---------------------------------------------------

// recentTimings is the site's last 24 hours, read at most once a minute.
func (s *Server) recentTimings(ctx context.Context, site store.Site) *laravel.Timings {
	if site.DeployedAt == nil || s.cfg.DryRun {
		return nil
	}
	s.ovc.mu.Lock()
	c, ok := s.ovc.timings[site.ID]
	s.ovc.mu.Unlock()
	if ok && time.Since(c.at) < time.Minute {
		return &c.t
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	t, err := s.deployer.Timings(ctx, site, 24*time.Hour)
	if err != nil {
		return nil
	}
	s.ovc.mu.Lock()
	if s.ovc.timings == nil {
		s.ovc.timings = map[int64]cachedTimings{}
	}
	s.ovc.timings[site.ID] = cachedTimings{t, time.Now()}
	s.ovc.mu.Unlock()
	return &t
}

// sparkPoint is one hour of the overview's response-time line.
type sparkPoint struct {
	X, Y  float64
	Label string
}

// spark draws hourly average response times as a line, 0 at the bottom.
func spark(hours []laravel.HourTime) (line, area string, pts []sparkPoint) {
	const w, top, bottom = 240.0, 4.0, 44.0
	var max time.Duration = 20 * time.Millisecond
	for _, h := range hours {
		if h.Avg > max {
			max = h.Avg
		}
	}
	if len(hours) < 2 {
		return "", "", nil
	}
	step := w / float64(len(hours)-1)
	var b strings.Builder
	for i, h := range hours {
		x := float64(i) * step
		y := bottom - float64(h.Avg)/float64(max)*(bottom-top)
		if i == 0 {
			fmt.Fprintf(&b, "M%.1f %.1f", x, y)
		} else {
			fmt.Fprintf(&b, " L%.1f %.1f", x, y)
		}
		label := h.Start.Format("15:04") + " · no requests"
		if h.Requests > 0 {
			label = fmt.Sprintf("%s · %s average · %d requests", h.Start.Format("15:04"), humanMs(h.Avg), h.Requests)
		}
		pts = append(pts, sparkPoint{X: x, Y: y, Label: label})
	}
	line = b.String()
	area = fmt.Sprintf("%s L%.1f %.1f L0 %.1f Z", line, w, bottom, bottom)
	return line, area, pts
}

func newGzipReader(b []byte) (io.Reader, error) { return gzip.NewReader(bytes.NewReader(b)) }

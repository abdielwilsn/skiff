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

// The Server page's Performance card: how many PHP requests run at once and
// how much memory MySQL keeps data in, with values suggested from the RAM.

type tuningData struct {
	MemMB            int
	MemBytes         int64
	Current          laravel.Tuning
	RecPHP, RecMySQL int
	PHP, MySQL       int // what the form shows
	MySQLInstalled   bool
	MinPHP, MaxPHP   int
	Err              string
}

func (s *Server) tuningData(ctx context.Context, h *laravel.Health) *tuningData {
	if s.cfg.DryRun || h == nil || h.MemTotal <= 0 {
		return nil
	}
	d := &tuningData{MemMB: int(h.MemTotal >> 20), MemBytes: h.MemTotal, MinPHP: laravel.MinPHPWorkers, MaxPHP: laravel.MaxPHPWorkers}
	d.RecPHP, d.RecMySQL = laravel.Recommended(d.MemMB)
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cur, err := s.deployer.CurrentTuning(ctx)
	if err != nil {
		d.Err = "Couldn't read the current settings: " + err.Error()
	}
	d.Current = cur
	d.MySQLInstalled = cur.MySQLMB > 0
	d.PHP, d.MySQL = cur.PHPWorkers, cur.MySQLMB
	if d.PHP == 0 {
		d.PHP = d.RecPHP
	}
	if d.MySQL == 0 {
		d.MySQL = d.RecMySQL
	}
	return d
}

// saveTuning applies the Performance card's settings as a job.
func (s *Server) saveTuning(w http.ResponseWriter, r *http.Request, _ store.Session) {
	back := func(msg string) {
		setFlash(w, "err", msg)
		redirect(w, r, "/server#performance")
	}
	php, err := strconv.Atoi(strings.TrimSpace(r.FormValue("php_workers")))
	if err != nil || php < laravel.MinPHPWorkers || php > laravel.MaxPHPWorkers {
		back("PHP processes must be a number from " + strconv.Itoa(laravel.MinPHPWorkers) + " to " + strconv.Itoa(laravel.MaxPHPWorkers) + ".")
		return
	}
	opcache := r.FormValue("opcache") == "1"
	mysql := 0
	if v := strings.TrimSpace(r.FormValue("mysql_mb")); v != "" {
		if mysql, err = strconv.Atoi(v); err != nil || mysql < 128 {
			back("MySQL memory must be at least 128 MB.")
			return
		}
	}
	if j, err := s.st.LatestJob("tuning"); err == nil && !j.Done() {
		redirect(w, r, "/jobs/"+strconv.FormatInt(j.ID, 10))
		return
	}
	id, err := s.runner.Enqueue(nil, "tuning", "Tune the server: "+strconv.Itoa(php)+" PHP processes"+map[bool]string{true: ", MySQL " + strconv.Itoa(mysql) + " MB", false: ""}[mysql > 0],
		func(ctx context.Context, log io.Writer) error {
			if err := s.deployer.ApplyTuning(ctx, log, php, mysql); err != nil {
				return err
			}
			_ = s.st.SetSetting(keyPHPWorkers, strconv.Itoa(php))
			cur, _ := s.st.Setting(keyOPcache)
			if (cur == "1") != opcache {
				if err := s.deployer.ApplyOPcache(ctx, log, opcache); err != nil {
					return err
				}
				_ = s.st.SetSetting(keyOPcache, map[bool]string{true: "1", false: ""}[opcache])
			}
			if mysql > 0 {
				_ = s.st.SetSetting(keyMySQLMB, strconv.Itoa(mysql))
			}
			return nil
		}, nil)
	if err != nil {
		s.serverError(w, err)
		return
	}
	redirect(w, r, "/jobs/"+strconv.FormatInt(id, 10))
}

// laravelPHPFrozen reports whether a Laravel site's PHP needs a reload to see
// changed files (OPcache set not to check them).
func laravelPHPFrozen(site store.Site) bool {
	return site.IsLaravel() && laravel.OPcacheFrozen()
}

package laravel

import (
	"context"
	"io"
	"strings"
	"testing"
)

func TestRecommended(t *testing.T) {
	for _, c := range []struct{ mem, php, mysql int }{
		{512, 5, 128},     // tiny: the floors
		{1024, 5, 256},    // 1 GB
		{4096, 20, 1024},  // 4 GB
		{8192, 40, 2048},  // 8 GB
		{65536, 64, 8192}, // 64 GB: the caps
	} {
		php, mysql := Recommended(c.mem)
		if php != c.php || mysql != c.mysql {
			t.Errorf("%d MB: got %d PHP / %d MB, want %d / %d", c.mem, php, mysql, c.php, c.mysql)
		}
	}
}

func TestApplyTuning(t *testing.T) {
	defer SetPHPWorkers(0)
	rec := &recorder{}
	d := &Deployer{Exec: rec}
	if err := d.ApplyTuning(context.Background(), io.Discard, 1, 0); err == nil {
		t.Error("accepted 1 PHP process")
	}
	if err := d.ApplyTuning(context.Background(), io.Discard, 30, 64); err == nil {
		t.Error("accepted 64 MB for MySQL")
	}
	if err := d.ApplyTuning(context.Background(), io.Discard, 30, 1024); err != nil {
		t.Fatal(err)
	}
	all := strings.Join(rec.scripts, "\n")
	for _, want := range []string{"N=30", "pool.d/skiff.conf", `reload`, "WANT=1073741824", "SET PERSIST innodb_buffer_pool_size = $SIZE"} {
		if !strings.Contains(all, want) {
			t.Errorf("tuning lacks %q", want)
		}
	}
	// PHP versions installed afterwards get the same size.
	if !strings.Contains(ensurePHPScript("8.4"), `WORKERS="30"`) {
		t.Error("new pools don't use the setting")
	}
	SetPHPWorkers(0)
	if !strings.Contains(ensurePHPScript("8.4"), `WORKERS="auto"`) {
		t.Error("without a setting, new pools should size themselves from the RAM")
	}
}

// Laravel sites get the /build/ caching block whenever Skiff writes their
// Nginx config.
func TestDeployCachesBuildAssets(t *testing.T) {
	rec := &recorder{}
	d := &Deployer{Exec: rec}
	site := siteForHTTPS()
	_ = d.configureNginx(context.Background(), io.Discard, site)
	var found bool
	for _, in := range rec.stdin {
		if strings.Contains(in, "location ^~ /build/ {") && strings.Contains(in, `Cache-Control "public, immutable"`) {
			found = true
		}
	}
	if !found {
		t.Error("no /build/ caching block for a Laravel site")
	}
}

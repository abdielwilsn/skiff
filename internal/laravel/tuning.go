package laravel

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync/atomic"

	"skiff/internal/executor"
	"skiff/internal/store"
)

// Server tuning. Two settings decide how much of the server's memory goes
// where, and Skiff picks defaults from its RAM:
//
//   - PHP workers: how many PHP-FPM processes each PHP version's pool (shared
//     by every site on that version) may run at once, i.e. how many PHP
//     requests are handled in parallel. Pools start processes on demand and
//     stop idle ones, so a high limit costs nothing until it's used.
//   - MySQL memory: InnoDB's buffer pool, which keeps data and indexes in
//     memory. MySQL resizes it while running (SET PERSIST), so changing it
//     needs no restart.

// PHP workers bounds.
const (
	MinPHPWorkers = 2
	MaxPHPWorkers = 200
	// phpWorkerMB is what one PHP process is assumed to use; a Laravel app
	// with Filament or Livewire is typically 60-100 MB.
	phpWorkerMB = 80
)

// Recommended returns the PHP workers and MySQL memory (MiB) Skiff suggests
// for a server with memMB of RAM: about 40% of it for PHP and 25% for MySQL,
// leaving the rest to Redis, Node apps, queue workers and the system.
func Recommended(memMB int) (phpWorkers, mysqlMB int) {
	phpWorkers = clamp(memMB*40/100/phpWorkerMB, 5, 64)
	mysqlMB = clamp(memMB/4, 128, 8192) / 128 * 128
	return phpWorkers, mysqlMB
}

func clamp(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

// phpWorkers is the pool size new PHP versions get; 0 means "work it out
// from the RAM" (see ensurePHPTemplate).
var phpWorkers atomic.Int64

// SetPHPWorkers sets the pool size used for PHP versions installed from now
// on (ApplyTuning changes existing ones).
func SetPHPWorkers(n int) { phpWorkers.Store(int64(n)) }

func phpWorkersSetting() string {
	if n := phpWorkers.Load(); n > 0 {
		return strconv.FormatInt(n, 10)
	}
	return "auto"
}

// Tuning is what the server is set to now.
type Tuning struct {
	PHPWorkers int // the first PHP pool's limit; 0 if no PHP version is installed
	PHPPools   int // how many PHP versions have a Skiff pool
	MySQLMB    int // InnoDB buffer pool in MiB; 0 if MySQL isn't running

	OPcacheFrozen bool // OPcache doesn't check PHP files for changes
}

// CurrentTuning reads the PHP pools' limit and MySQL's buffer pool.
func (d *Deployer) CurrentTuning(ctx context.Context) (Tuning, error) {
	script := fmt.Sprintf(`shopt -s nullglob
pools=(/etc/php/*/fpm/pool.d/%[1]s.conf)
echo "pools=${#pools[@]}"
[ ${#pools[@]} -gt 0 ] && echo "php=$(sed -n 's/^pm.max_children *= *//p' "${pools[0]}" | head -n1)"
ini=(/etc/php/*/fpm/conf.d/%[2]s)
echo "opcache=${#ini[@]}"
if command -v mysql >/dev/null 2>&1 && systemctl is-active --quiet mysql 2>/dev/null; then
    echo "mysql=$(mysql --user=root -N -e 'SELECT @@innodb_buffer_pool_size DIV 1048576' 2>/dev/null || true)"
fi
true`, SiteUser, opcacheIni)
	var out bytes.Buffer
	if err := d.Exec.Run(ctx, script, executor.Options{}, &out); err != nil {
		return Tuning{}, err
	}
	var t Tuning
	for _, line := range strings.Split(out.String(), "\n") {
		k, v, _ := strings.Cut(strings.TrimSpace(line), "=")
		n, _ := strconv.Atoi(strings.TrimSpace(v))
		switch k {
		case "pools":
			t.PHPPools = n
		case "php":
			t.PHPWorkers = n
		case "mysql":
			t.MySQLMB = n
		case "opcache":
			t.OPcacheFrozen = n > 0
		}
	}
	return t, nil
}

// ApplyTuning sets every PHP version's pool to phpWorkers processes (and
// keeps idle ones for a minute, so a busy site doesn't keep starting new
// ones) and, if mysqlMB > 0 and MySQL is running, its buffer pool, without a
// restart. PHP-FPM reloads gracefully: requests in progress finish first.
func (d *Deployer) ApplyTuning(ctx context.Context, w io.Writer, workers, mysqlMB int) error {
	if workers < MinPHPWorkers || workers > MaxPHPWorkers {
		return fmt.Errorf("PHP workers must be between %d and %d", MinPHPWorkers, MaxPHPWorkers)
	}
	if mysqlMB != 0 && (mysqlMB < 128 || mysqlMB > 1<<20) {
		return fmt.Errorf("MySQL memory must be at least 128 MB")
	}
	step(w, "PHP: up to %d processes per PHP version", workers)
	php := fmt.Sprintf(`N=%[1]d
shopt -s nullglob
n=0
for f in /etc/php/*/fpm/pool.d/%[2]s.conf; do
    v="$(echo "$f" | cut -d/ -f4)"
    sed -i -E "s/^pm.max_children *=.*/pm.max_children = $N/; s/^pm.process_idle_timeout *=.*/pm.process_idle_timeout = 60s/" "$f"
    service "php$v-fpm" reload
    echo "PHP $v: up to $N processes"
    n=$((n + 1))
done
[ "$n" -gt 0 ] || echo "No PHP version is installed yet; new ones get $N processes."`, workers, SiteUser)
	if err := d.run(ctx, w, php, executor.Options{}); err != nil {
		return err
	}
	SetPHPWorkers(workers)
	if mysqlMB == 0 {
		return nil
	}
	step(w, "MySQL: %d MB for data and indexes", mysqlMB)
	mysql := fmt.Sprintf(`if ! command -v mysql >/dev/null 2>&1 || ! systemctl is-active --quiet mysql; then
    echo "MySQL isn't installed; skipping."
    exit 0
fi
q() { mysql --user=root -N -e "$1"; }
# While running, MySQL only takes multiples of chunk size x instances (the
# instances are fixed at startup), and nothing below one such step.
UNIT=$(q 'SELECT @@innodb_buffer_pool_chunk_size * @@innodb_buffer_pool_instances')
WANT=%[1]d
SIZE=$(( (WANT + UNIT / 2) / UNIT * UNIT ))
[ "$SIZE" -ge "$UNIT" ] || SIZE=$UNIT
if [ "$SIZE" != "$WANT" ]; then
    echo "MySQL sizes its memory in steps of $((UNIT >> 20)) MB on this server, so it gets $((SIZE >> 20)) MB."
fi
BEFORE=$(q 'SELECT @@innodb_buffer_pool_size')
q "SET PERSIST innodb_buffer_pool_size = $SIZE"
NOW=$(q 'SELECT @@innodb_buffer_pool_size')
if [ "$NOW" != "$SIZE" ]; then
    echo "MySQL didn't accept it: $(q "SHOW STATUS LIKE 'Innodb_buffer_pool_resize_status'" | cut -f2-)" >&2
    exit 1
fi
if [ "$NOW" = "$BEFORE" ]; then
    echo "MySQL already has $((NOW >> 20)) MB."
else
    echo "MySQL now has $((NOW >> 20)) MB (was $((BEFORE >> 20)) MB); it moves data over in the background, with no restart."
fi`, int64(mysqlMB)<<20)
	return d.run(ctx, w, mysql, executor.Options{})
}

// OPcache without file checks, opt-in (Server page). PHP normally checks
// every cached file for changes every couple of seconds; with
// validate_timestamps off it never does, which saves those checks on every
// request. Code then only changes when PHP-FPM reloads: Skiff reloads it on
// every deploy and rollback, and with this on, also after a .env save or a
// command (RefreshPHP).

const opcacheIni = "99-skiff-opcache.ini"

var opcacheFrozen atomic.Bool

// OPcacheFrozen reports whether OPcache is set not to check files.
func OPcacheFrozen() bool { return opcacheFrozen.Load() }

// SetOPcacheFrozen records whether OPcache skips file checks, for PHP
// versions installed from now on and for RefreshPHP.
func SetOPcacheFrozen(on bool) { opcacheFrozen.Store(on) }

func opcacheSetting() string {
	if opcacheFrozen.Load() {
		return "on"
	}
	return "off"
}

// ApplyOPcache turns file checks off (on = true) or back on for every PHP
// version's FPM, and reloads them.
func (d *Deployer) ApplyOPcache(ctx context.Context, w io.Writer, on bool) error {
	if on {
		step(w, "OPcache: don't check PHP files for changes")
	} else {
		step(w, "OPcache: check PHP files for changes (PHP's default)")
	}
	script := fmt.Sprintf(`ON=%[1]t
shopt -s nullglob
n=0
for d in /etc/php/*/fpm/conf.d; do
    v="$(echo "$d" | cut -d/ -f4)"
    f="$d/%[2]s"
    if [ "$ON" = true ]; then
        printf '; Managed by Skiff (Server page): code changes only when PHP-FPM reloads.\nopcache.validate_timestamps=0\n' > "$f"
    else
        rm -f "$f"
    fi
    service "php$v-fpm" reload
    echo "PHP $v: done"
    n=$((n + 1))
done
[ "$n" -gt 0 ] || echo "No PHP version is installed yet."`, on, opcacheIni)
	if err := d.run(ctx, w, script, executor.Options{}); err != nil {
		return err
	}
	SetOPcacheFrozen(on)
	return nil
}

// RefreshPHP makes a Laravel site's PHP pick up changed files or settings
// (after a .env save or a command): PHP-FPM reloads if OPcache doesn't check
// files, and Octane restarts if the site uses it.
func (d *Deployer) RefreshPHP(ctx context.Context, w io.Writer, site store.Site) {
	if !site.IsLaravel() {
		return
	}
	if opcacheFrozen.Load() && ValidPHP(site.PHPVersion) {
		if err := d.run(ctx, w, "service php"+site.PHPVersion+"-fpm reload", executor.Options{}); err != nil {
			fmt.Fprintf(w, "Couldn't reload PHP-FPM: %v\n", err)
		}
	}
	d.RefreshOctane(ctx, w, site)
}

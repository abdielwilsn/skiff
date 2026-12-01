package laravel

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"

	"skiff/internal/executor"
	"skiff/internal/shell"
	"skiff/internal/store"
)

// Daemons: any long-running command of a site, such as Horizon
// (php artisan horizon), Pulse's php artisan pulse:check, a Node worker or a
// Python consumer. Each runs as skiff-<domain>-daemon-<name>@N.service
// (N = 1..processes), as the site user in the live release, restarts when it
// crashes and is restarted on every deploy and rollback, like queue workers.
// Non-Laravel sites' daemons get the site's .env in their environment, as
// their app does; Laravel reads its .env itself.

const (
	MaxDaemons          = 10
	MaxDaemonProcesses  = 10
	daemonUnitSeparator = "-daemon-"
)

var daemonNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,29}$`)

// ValidDaemonName accepts lowercase names like "horizon" or "pulse-check".
func ValidDaemonName(n string) bool { return daemonNameRe.MatchString(n) }

func daemonUnit(domain, name string) string {
	return unitPrefix(domain) + daemonUnitSeparator + name + "@.service"
}

func daemonScript(domain, name string) string {
	return "/usr/local/lib/skiff/" + domain + "-daemon-" + name + ".sh"
}

// ApplyDaemons makes the site's daemons match its settings: writes each
// one's start script and unit, (re)starts its processes, and stops and
// removes daemons (and processes) that are no longer wanted. Safe to run on
// every deploy.
func (d *Deployer) ApplyDaemons(ctx context.Context, w io.Writer, site store.Site) error {
	if err := checkDomainPath(site.Domain); err != nil {
		return err
	}
	names := make([]string, 0, len(site.Daemons))
	for _, dm := range site.Daemons {
		if !ValidDaemonName(dm.Name) || !ValidStartCommand(dm.Command) || dm.Processes < 1 || dm.Processes > MaxDaemonProcesses {
			return fmt.Errorf("invalid daemon %q", dm.Name)
		}
		names = append(names, fmt.Sprintf("%s ×%d", dm.Name, dm.Processes))
	}
	if len(names) == 0 {
		step(w, "Daemons: none")
	} else {
		step(w, "Daemons: %s", strings.Join(names, ", "))
	}
	p := unitPrefix(site.Domain) + daemonUnitSeparator
	q := shell.Quote
	var b strings.Builder
	b.WriteString(locate(site.Domain))
	fmt.Fprintf(&b, "P=%s\nD=%s\nWANTS=%s/multi-user.target.wants\nmkdir -p /usr/local/lib/skiff\nshopt -s nullglob\nKEEP=\" \"\n", q(p), q(site.Domain), unitDir)
	for _, dm := range site.Daemons {
		envExec := ""
		if !site.IsLaravel() {
			// As for app servers: the .env is read by "skiff env-exec" running
			// as the site user, so a link the site planted can't make root
			// read another file.
			envExec = SkiffBin + " env-exec $SITE/shared/.env "
		}
		start := fmt.Sprintf("#!/bin/bash\n# Managed by Skiff: daemon %s of %s\nexport PATH=%s\nexec %s\n",
			dm.Name, site.Domain, runtimePath(site), strings.TrimSpace(dm.Command))
		fmt.Fprintf(&b, `
N=%[1]s
COUNT=%[2]d
KEEP="$KEEP$N "
cat > %[3]s <<'SKIFF_START_EOF'
%[4]sSKIFF_START_EOF
chmod 755 %[3]s
cat > %[5]s/$P$N@.service <<EOF
# Managed by Skiff
[Unit]
Description=Skiff daemon $N (%%i) for $D
After=network.target

[Service]
Type=simple
User=%[6]s
Group=%[6]s
WorkingDirectory=$APP
Environment=PATH=%[7]s
Environment=SKIFF_PROCESS=%%i
ExecStart=%[8]s%[9]s
Restart=always
RestartSec=3
KillSignal=SIGTERM
SuccessExitStatus=143
TimeoutStopSec=60

[Install]
WantedBy=multi-user.target
EOF
systemctl daemon-reload
for i in $(seq 1 "$COUNT"); do
    systemctl enable "$P$N@$i.service" >/dev/null 2>&1
    systemctl restart "$P$N@$i.service"
done
for link in "$WANTS"/$P$N@*.service; do
    i="${link##*@}"; i="${i%%.service}"
    if [ "$i" -gt "$COUNT" ] 2>/dev/null; then
        systemctl disable --now "$P$N@$i.service" >/dev/null 2>&1 || true
    fi
done
`, q(dm.Name), dm.Processes, q(daemonScript(site.Domain, dm.Name)), start, unitDir, SiteUser, runtimePath(site), envExec, daemonScript(site.Domain, dm.Name))
	}
	// Daemons that were removed: stop every process and delete their files.
	fmt.Fprintf(&b, `
for unit in %[1]s/$P*@.service; do
    N="$(basename "$unit")"; N="${N#"$P"}"; N="${N%%@.service}"
    case "$KEEP" in *" $N "*) continue ;; esac
    for link in "$WANTS"/$P$N@*.service; do systemctl disable --now "$(basename "$link")" >/dev/null 2>&1 || true; done
    systemctl stop "$P$N@*.service" 2>/dev/null || true
    rm -f "$unit" %[2]s
    systemctl reset-failed "$P$N@*" 2>/dev/null || true
    echo "Removed daemon $N"
done
systemctl daemon-reload
sleep 2
for N in $KEEP; do
    echo "$N: $(systemctl list-units --plain --no-legend --state=active "$P$N@*.service" | wc -l) running"
done
true`, unitDir, `"/usr/local/lib/skiff/$D-daemon-$N.sh"`)
	return d.run(ctx, w, b.String(), executor.Options{})
}

// RestartDaemons restarts the site's daemons (after a deploy, rollback or
// .env change), if it has any.
func (d *Deployer) RestartDaemons(ctx context.Context, w io.Writer, site store.Site) error {
	if len(site.Daemons) == 0 {
		return nil
	}
	return d.ApplyDaemons(ctx, w, site)
}

// DaemonStatus counts each daemon's running processes.
func (d *Deployer) DaemonStatus(ctx context.Context, site store.Site) (map[string]int, error) {
	p := unitPrefix(site.Domain) + daemonUnitSeparator
	script := fmt.Sprintf(`systemctl list-units --plain --no-legend --state=active %s 2>/dev/null | awk '{print $1}' || true`, shell.Quote(p+"*@*.service"))
	var out bytes.Buffer
	if err := d.Exec.Run(ctx, script, executor.Options{}, &out); err != nil {
		return nil, err
	}
	counts := map[string]int{}
	for _, line := range strings.Split(out.String(), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, p) {
			continue
		}
		name, inst, ok := strings.Cut(strings.TrimPrefix(line, p), "@")
		if !ok {
			continue
		}
		if _, err := strconv.Atoi(strings.TrimSuffix(inst, ".service")); err == nil {
			counts[name]++
		}
	}
	return counts, nil
}

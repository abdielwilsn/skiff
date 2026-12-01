package laravel

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"time"

	"skiff/internal/executor"
	"skiff/internal/shell"
	"skiff/internal/store"
)

// Cron jobs: commands run on a schedule, for any site. Each is a systemd
// timer and a oneshot service, skiff-<domain>-cron-<name>.{timer,service},
// running as the site user in the live release (non-Laravel sites get their
// .env, as their app does). A run is skipped while the previous one is
// still going. Schedules use cron's syntax and are translated to systemd's.

const MaxCrons = 20

var cronNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,29}$`)

// ValidCronName accepts lowercase names like "sitemap" or "clean-tmp".
func ValidCronName(n string) bool { return cronNameRe.MatchString(n) }

var cronPresets = map[string]string{
	"@hourly": "hourly", "@daily": "daily", "@midnight": "daily", "@weekly": "weekly",
	"@monthly": "monthly", "@yearly": "yearly", "@annually": "yearly",
}

var dayNames = []string{"Sun", "Mon", "Tue", "Wed", "Thu", "Fri", "Sat", "Sun"}

var cronFieldRe = regexp.MustCompile(`^(\*|[0-9]+|[a-z]{3})(?:-([0-9]+|[a-z]{3}))?(?:/([0-9]+))?$`)

// CronCalendar translates a cron schedule ("*/5 * * * *", "0 3 * * 1-5",
// "@daily") into a systemd OnCalendar expression.
func CronCalendar(schedule string) (string, error) {
	sched := strings.ToLower(strings.Join(strings.Fields(schedule), " "))
	if c, ok := cronPresets[sched]; ok {
		return c, nil
	}
	f := strings.Fields(sched)
	if len(f) != 5 {
		return "", fmt.Errorf("a schedule has 5 fields (minute hour day month weekday), like */5 * * * *, or is @hourly, @daily, @weekly or @monthly")
	}
	type spec struct {
		name     string
		min, max int
		days     bool
	}
	specs := []spec{{"minute", 0, 59, false}, {"hour", 0, 23, false}, {"day of the month", 1, 31, false}, {"month", 1, 12, false}, {"weekday", 0, 7, true}}
	out := make([]string, 5)
	for i, field := range f {
		sp := specs[i]
		var parts []string
		for _, item := range strings.Split(field, ",") {
			m := cronFieldRe.FindStringSubmatch(item)
			if m == nil {
				return "", fmt.Errorf("%q isn't a valid %s", item, sp.name)
			}
			num := func(v string) (int, error) {
				if sp.days {
					for d, n := range dayNames {
						if strings.EqualFold(n, v) {
							return d, nil
						}
					}
				}
				n, err := strconv.Atoi(v)
				if err != nil || n < sp.min || n > sp.max {
					return 0, fmt.Errorf("%q is outside %d–%d for the %s", v, sp.min, sp.max, sp.name)
				}
				return n, nil
			}
			lo, hi, step := m[1], m[2], m[3]
			if lo == "*" && hi != "" {
				return "", fmt.Errorf("%q isn't a valid %s", item, sp.name)
			}
			if hi != "" && step != "" {
				return "", fmt.Errorf("ranges with a step (%s) aren't supported; list the values instead", item)
			}
			if step != "" {
				n, err := strconv.Atoi(step)
				if err != nil || n < 1 || n > sp.max {
					return "", fmt.Errorf("%q has an invalid step", item)
				}
				if sp.days {
					return "", fmt.Errorf("steps aren't supported for the weekday")
				}
			}
			switch {
			case lo == "*" && step == "":
				parts = append(parts, "*")
			case lo == "*":
				parts = append(parts, fmt.Sprintf("%d/%s", sp.min, step))
			default:
				a, err := num(lo)
				if err != nil {
					return "", err
				}
				v := strconv.Itoa(a)
				if sp.days {
					v = dayNames[a]
				}
				if hi != "" {
					b, err := num(hi)
					if err != nil {
						return "", err
					}
					if b < a && !(sp.days && b == 0) {
						return "", fmt.Errorf("%q goes backwards", item)
					}
					if sp.days {
						v += ".." + dayNames[b]
					} else {
						v += ".." + strconv.Itoa(b)
					}
				}
				if step != "" {
					v += "/" + step
				}
				parts = append(parts, v)
			}
		}
		out[i] = strings.Join(parts, ",")
	}
	cal := fmt.Sprintf("*-%s-%s %s:%s:00", out[3], out[2], out[1], out[0])
	if out[4] != "*" {
		cal = out[4] + " " + cal
	}
	return cal, nil
}

func cronScript(domain, name string) string {
	return "/usr/local/lib/skiff/" + domain + "-cron-" + name + ".sh"
}

// ApplyCrons makes the site's timers match its cron jobs: writes each one's
// script, service and timer, and removes jobs that are gone.
func (d *Deployer) ApplyCrons(ctx context.Context, w io.Writer, site store.Site) error {
	if err := checkDomainPath(site.Domain); err != nil {
		return err
	}
	var names []string
	cals := map[string]string{}
	for _, c := range site.Crons {
		cal, err := CronCalendar(c.Schedule)
		if err != nil || !ValidCronName(c.Name) || !ValidStartCommand(c.Command) {
			return fmt.Errorf("invalid cron job %q", c.Name)
		}
		cals[c.Name] = cal
		names = append(names, c.Name+" ("+c.Schedule+")")
	}
	if len(names) == 0 {
		step(w, "Cron jobs: none")
	} else {
		step(w, "Cron jobs: %s", strings.Join(names, ", "))
	}
	q := shell.Quote
	var b strings.Builder
	b.WriteString(locate(site.Domain))
	fmt.Fprintf(&b, "P=%s\nD=%s\nmkdir -p /usr/local/lib/skiff\nshopt -s nullglob\nKEEP=\" \"\n", q(unitPrefix(site.Domain)+"-cron-"), q(site.Domain))
	for _, c := range site.Crons {
		envExec := ""
		if !site.IsLaravel() {
			envExec = SkiffBin + " env-exec $SITE/shared/.env "
		}
		start := fmt.Sprintf("#!/bin/bash\n# Managed by Skiff: cron job %s of %s\nexport PATH=%s\nexec %s\n",
			c.Name, site.Domain, runtimePath(site), strings.TrimSpace(c.Command))
		fmt.Fprintf(&b, `
N=%[1]s
CAL=%[2]s
KEEP="$KEEP$N "
systemd-analyze calendar "$CAL" >/dev/null 2>&1 || { echo "systemd doesn't accept the schedule of $N ($CAL)." >&2; exit 1; }
cat > %[3]s <<'SKIFF_START_EOF'
%[4]sSKIFF_START_EOF
chmod 755 %[3]s
cat > %[5]s/$P$N.service <<EOF
# Managed by Skiff
[Unit]
Description=Skiff cron job $N for $D

[Service]
Type=oneshot
User=%[6]s
Group=%[6]s
WorkingDirectory=$APP
Environment=PATH=%[7]s
ExecStart=%[8]s%[9]s
EOF
cat > %[5]s/$P$N.timer <<EOF
# Managed by Skiff
[Unit]
Description=Run cron job $N for $D ($CAL)

[Timer]
OnCalendar=$CAL
AccuracySec=1s

[Install]
WantedBy=timers.target
EOF
`, q(c.Name), q(cals[c.Name]), q(cronScript(site.Domain, c.Name)), start, unitDir, SiteUser, runtimePath(site), envExec, cronScript(site.Domain, c.Name))
	}
	fmt.Fprintf(&b, `
systemctl daemon-reload
for N in $KEEP; do
    systemctl enable "$P$N.timer" >/dev/null 2>&1
    systemctl restart "$P$N.timer"
done
for t in %[1]s/$P*.timer; do
    N="$(basename "$t" .timer)"; N="${N#"$P"}"
    case "$KEEP" in *" $N "*) continue ;; esac
    systemctl disable --now "$P$N.timer" >/dev/null 2>&1 || true
    systemctl stop "$P$N.service" 2>/dev/null || true
    rm -f "$t" "%[1]s/$P$N.service" "/usr/local/lib/skiff/$D-cron-$N.sh"
    systemctl reset-failed "$P$N.service" 2>/dev/null || true
    echo "Removed cron job $N"
done
systemctl daemon-reload
for N in $KEEP; do
    echo "$N: next run $(systemctl show -p NextElapseUSecRealtime --value "$P$N.timer" 2>/dev/null)"
done
true`, unitDir)
	return d.run(ctx, w, b.String(), executor.Options{})
}

// CronState is how a cron job last ran and when it runs next.
type CronState struct {
	Running  bool
	LastRun  time.Time // zero if it hasn't run since the server started
	LastOK   bool
	ExitCode string
	Next     time.Time
}

// CronStatus reads every cron job's last and next run.
func (d *Deployer) CronStatus(ctx context.Context, site store.Site) (map[string]CronState, error) {
	if len(site.Crons) == 0 {
		return nil, nil
	}
	p := unitPrefix(site.Domain) + "-cron-"
	var b strings.Builder
	for _, c := range site.Crons {
		fmt.Fprintf(&b, "echo \"cron=%[1]s|$(systemctl show --timestamp=unix -p ActiveState --value %[2]s.service 2>/dev/null)|$(systemctl show --timestamp=unix -p ExecMainExitTimestamp --value %[2]s.service 2>/dev/null)|$(systemctl show -p Result --value %[2]s.service 2>/dev/null)|$(systemctl show -p ExecMainStatus --value %[2]s.service 2>/dev/null)|$(systemctl show --timestamp=unix -p NextElapseUSecRealtime --value %[2]s.timer 2>/dev/null)\"\n",
			c.Name, shell.Quote(p+c.Name))
	}
	var out bytes.Buffer
	if err := d.Exec.Run(ctx, b.String(), executor.Options{}, &out); err != nil {
		return nil, err
	}
	// Unix timestamps ("@1700000000"); a timer's next run comes as a date
	// whatever --timestamp says.
	unix := func(v string) time.Time {
		v = strings.TrimSpace(v)
		if n, err := strconv.ParseInt(strings.TrimPrefix(v, "@"), 10, 64); err == nil && n > 0 {
			return time.Unix(n, 0)
		}
		if t, err := time.Parse("Mon 2006-01-02 15:04:05 MST", v); err == nil {
			return t
		}
		return time.Time{}
	}
	states := map[string]CronState{}
	for _, line := range strings.Split(out.String(), "\n") {
		v, ok := strings.CutPrefix(strings.TrimSpace(line), "cron=")
		if !ok {
			continue
		}
		f := strings.Split(v, "|")
		if len(f) < 6 {
			continue
		}
		st := CronState{Running: f[1] == "activating" || f[1] == "active", LastRun: unix(f[2]), LastOK: f[3] == "success", ExitCode: f[4], Next: unix(f[5])}
		states[f[0]] = st
	}
	return states, nil
}

// RunCron starts a cron job now, without waiting for it.
func (d *Deployer) RunCron(ctx context.Context, w io.Writer, site store.Site, name string) error {
	if !ValidCronName(name) || checkDomainPath(site.Domain) != nil {
		return fmt.Errorf("invalid cron job")
	}
	unit := unitPrefix(site.Domain) + "-cron-" + name + ".service"
	return d.run(ctx, w, fmt.Sprintf("systemctl start --no-block %s\necho \"Started %s; its output goes to the site's Logs page.\"", shell.Quote(unit), name), executor.Options{})
}

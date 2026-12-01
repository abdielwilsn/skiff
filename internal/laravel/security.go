package laravel

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"skiff/internal/executor"
	"skiff/internal/shell"
)

// Server security, from the Security page:
//
//   - Firewall: ufw, denying incoming connections except SSH (every port
//     sshd listens on, plus 22, so a change can never lock you out), HTTP,
//     HTTPS, the panel's port and any extra ports you list. Skiff's rules
//     carry the comment "skiff" and are replaced as a set; rules you added
//     yourself are left alone.
//   - Brute-force protection: fail2ban, banning an address for an hour after
//     5 failed SSH logins or 5 failed panel logins within 10 minutes.
//   - Automatic security updates: Ubuntu's unattended-upgrades, optionally
//     rebooting at 04:00 when an update needs it.

// SecurityStatus is the current state of the Security page's settings.
type SecurityStatus struct {
	UFWInstalled bool
	Firewall     bool     // ufw is active
	Rules        []string // "ufw status" rule lines
	SSHPorts     []int

	Fail2ban bool // installed and running
	Jails    []Jail

	AutoUpdates bool // unattended-upgrades installed and enabled
	AutoReboot  bool
	RebootReq   bool // an update is waiting for a reboot
}

// Jail is a fail2ban jail and the addresses it has banned now.
type Jail struct {
	Name        string
	Failed      int // currently failed attempts it's counting
	TotalBanned int
	Banned      []string
}

const securityStatusScript = `ssh_ports() {
    { sshd -T 2>/dev/null | awk '$1 == "port" {print $2}'
      systemctl show ssh.socket -p Listen --value 2>/dev/null | grep -oE '[0-9]+ *\(Stream\)' | grep -oE '^[0-9]+'
      ss -Htlnp 2>/dev/null | awk '/"sshd"|"systemd".*ssh/ {n = split($4, a, ":"); print a[n]}'
      echo 22
    } | grep -E '^[0-9]+$' | sort -un
}
for p in $(ssh_ports); do echo "ssh=$p"; done
if command -v ufw >/dev/null 2>&1; then
    echo "ufw=installed"
    ufw status 2>/dev/null | sed -n '1s/^Status: */ufwstatus=/p; /^--/,$ { /^--/d; /^$/d; s/^/rule=/p }'
fi
if command -v fail2ban-client >/dev/null 2>&1 && systemctl is-active --quiet fail2ban; then
    echo "fail2ban=on"
    for j in $(fail2ban-client status 2>/dev/null | sed -n 's/.*Jail list:[[:space:]]*//p' | tr ',' ' '); do
        st="$(fail2ban-client status "$j" 2>/dev/null)"
        echo "jail=$j|$(echo "$st" | sed -n 's/.*Currently failed:[[:space:]]*//p')|$(echo "$st" | sed -n 's/.*Total banned:[[:space:]]*//p')|$(echo "$st" | sed -n 's/.*Banned IP list:[[:space:]]*//p')"
    done
fi
if dpkg-query -W -f='${Status}' unattended-upgrades 2>/dev/null | grep -q "install ok installed" &&
   apt-config dump 2>/dev/null | grep -q '^APT::Periodic::Unattended-Upgrade "1"'; then
    echo "autoupdates=on"
fi
apt-config dump 2>/dev/null | grep -q '^Unattended-Upgrade::Automatic-Reboot "true"' && echo "autoreboot=on"
[ -f /var/run/reboot-required ] && echo "reboot=required"
true`

// SecurityStatus reads the firewall, fail2ban and automatic updates.
func (d *Deployer) SecurityStatus(ctx context.Context) (SecurityStatus, error) {
	var out bytes.Buffer
	var st SecurityStatus
	if err := d.Exec.Run(ctx, securityStatusScript, executor.Options{}, &out); err != nil {
		return st, err
	}
	for _, line := range strings.Split(out.String(), "\n") {
		k, v, ok := strings.Cut(strings.TrimRight(line, "\r"), "=")
		if !ok {
			continue
		}
		switch k {
		case "ssh":
			if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
				st.SSHPorts = append(st.SSHPorts, n)
			}
		case "ufw":
			st.UFWInstalled = true
		case "ufwstatus":
			st.Firewall = strings.TrimSpace(v) == "active"
		case "rule":
			st.Rules = append(st.Rules, strings.Join(strings.Fields(v), " "))
		case "fail2ban":
			st.Fail2ban = true
		case "jail":
			f := strings.SplitN(v, "|", 4)
			if len(f) < 4 {
				continue
			}
			j := Jail{Name: f[0]}
			j.Failed, _ = strconv.Atoi(strings.TrimSpace(f[1]))
			j.TotalBanned, _ = strconv.Atoi(strings.TrimSpace(f[2]))
			j.Banned = strings.Fields(f[3])
			st.Jails = append(st.Jails, j)
		case "autoupdates":
			st.AutoUpdates = true
		case "autoreboot":
			st.AutoReboot = true
		case "reboot":
			st.RebootReq = true
		}
	}
	sort.Ints(st.SSHPorts)
	return st, nil
}

var portRe = regexp.MustCompile(`^([0-9]{1,5})(?::([0-9]{1,5}))?(?:/(tcp|udp))?$`)

// ParsePorts reads extra firewall ports, separated by commas, spaces or
// lines: "8080", "3000/udp", "6000:6100/tcp".
func ParsePorts(s string) ([]string, error) {
	var out []string
	seen := map[string]bool{}
	for _, f := range strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ' ' || r == '\n' || r == '\r' || r == '\t' }) {
		m := portRe.FindStringSubmatch(f)
		if m == nil {
			return nil, fmt.Errorf("%q isn't a port: use a number like 8080, optionally a range (6000:6100) and /tcp or /udp", f)
		}
		lo, _ := strconv.Atoi(m[1])
		hi := lo
		if m[2] != "" {
			hi, _ = strconv.Atoi(m[2])
		}
		if lo < 1 || hi > 65535 || hi < lo {
			return nil, fmt.Errorf("%q is outside 1–65535", f)
		}
		if m[2] != "" && m[3] == "" {
			return nil, fmt.Errorf("a port range needs /tcp or /udp: %q", f)
		}
		if !seen[f] {
			seen[f] = true
			out = append(out, f)
		}
	}
	if len(out) > 30 {
		return nil, fmt.Errorf("at most 30 extra ports")
	}
	return out, nil
}

// EnableFirewall turns on ufw with Skiff's rules: SSH always, HTTP and
// HTTPS, the panel's port when panelPort isn't 0, and extra ports.
func (d *Deployer) EnableFirewall(ctx context.Context, w io.Writer, panelPort int, extra []string) error {
	for _, p := range extra {
		if !portRe.MatchString(p) {
			return fmt.Errorf("invalid port %q", p)
		}
	}
	step(w, "Firewall (ufw)")
	var rules strings.Builder
	rules.WriteString("allow 80/tcp 'skiff: HTTP'\nallow 443/tcp 'skiff: HTTPS'\nallow 443/udp 'skiff: HTTP/3'\n")
	if panelPort > 0 && panelPort < 65536 {
		fmt.Fprintf(&rules, "allow %d/tcp 'skiff: panel'\n", panelPort)
	}
	for _, p := range extra {
		if !strings.Contains(p, "/") {
			p += "/tcp"
		}
		fmt.Fprintf(&rules, "allow %s 'skiff: extra'\n", p)
	}
	script := pkgsInstalledFn + securityStatusScript[:strings.Index(securityStatusScript, "for p in")] + `export DEBIAN_FRONTEND=noninteractive
if ! command -v ufw >/dev/null 2>&1; then
    echo "Installing ufw"
    apt_update
    apt_install ufw
fi
# Skiff's earlier rules go first (rules with other comments are kept).
while :; do
    n="$(ufw status numbered 2>/dev/null | grep "# skiff" | sed -n '1s/^\[ *\([0-9]*\)\].*/\1/p' || true)"
    [ -n "$n" ] || break
    ufw --force delete "$n" >/dev/null
done
ufw default deny incoming >/dev/null
ufw default allow outgoing >/dev/null
for p in $(ssh_ports); do
    ufw allow "$p/tcp" comment "skiff: SSH" >/dev/null
    echo "Allowing SSH on port $p"
done
while read -r verb port comment; do
    [ -n "$verb" ] || continue
    comment="${comment#\'}"; comment="${comment%\'}"
    ufw "$verb" "$port" comment "$comment" >/dev/null
    echo "Allowing $port ($comment)"
done <<'RULES'
` + rules.String() + `RULES
ufw --force enable
ufw status verbose`
	return d.run(ctx, w, script, executor.Options{})
}

// DisableFirewall turns ufw off, keeping its rules for next time.
func (d *Deployer) DisableFirewall(ctx context.Context, w io.Writer) error {
	step(w, "Turning the firewall off")
	return d.run(ctx, w, `if command -v ufw >/dev/null 2>&1; then ufw --force disable; else echo "ufw isn't installed."; fi`, executor.Options{})
}

// PanelFailRegex matches the line the panel logs for a failed login, for
// fail2ban.
const PanelFailRegex = `panel login failed"? ip=<HOST>`

// EnableFail2ban installs fail2ban with jails for SSH and the panel's login.
func (d *Deployer) EnableFail2ban(ctx context.Context, w io.Writer, panelPort int) error {
	step(w, "Brute-force protection (fail2ban)")
	ports := "http,https"
	if panelPort > 0 && panelPort < 65536 {
		ports += "," + strconv.Itoa(panelPort)
	}
	script := pkgsInstalledFn + securityStatusScript[:strings.Index(securityStatusScript, "for p in")] + fmt.Sprintf(`export DEBIAN_FRONTEND=noninteractive
# python3-systemd lets fail2ban read the journal (sshd and the panel log there).
if ! pkgs_installed fail2ban python3-systemd; then
    echo "Installing fail2ban"
    apt_update
    apt_install fail2ban python3-systemd
fi
SSHP="$(ssh_ports | paste -sd, -)"
cat > /etc/fail2ban/filter.d/skiff-panel.conf <<'EOF'
# Managed by Skiff: failed logins to the Skiff panel.
[Definition]
failregex = %[1]s
ignoreregex =
EOF
cat > /etc/fail2ban/jail.d/skiff.local <<EOF
# Managed by Skiff (Security page). Ban for an hour after 5 failures in 10 minutes.
[DEFAULT]
bantime = 1h
findtime = 10m
maxretry = 5
ignoreip = 127.0.0.1/8 ::1

[sshd]
enabled = true
backend = systemd
port = $SSHP

[skiff-panel]
enabled = true
backend = systemd
journalmatch = _SYSTEMD_UNIT=skiff.service
filter = skiff-panel
port = %[2]s
EOF
systemctl enable fail2ban >/dev/null 2>&1 || true
systemctl restart fail2ban
for i in $(seq 1 20); do fail2ban-client ping >/dev/null 2>&1 && break; sleep 1; done
fail2ban-client status`, PanelFailRegex, ports)
	return d.run(ctx, w, script, executor.Options{})
}

// DisableFail2ban stops fail2ban (lifting every ban) and removes Skiff's jails.
func (d *Deployer) DisableFail2ban(ctx context.Context, w io.Writer) error {
	step(w, "Turning brute-force protection off")
	return d.run(ctx, w, `rm -f /etc/fail2ban/jail.d/skiff.local /etc/fail2ban/filter.d/skiff-panel.conf
if systemctl list-unit-files fail2ban.service >/dev/null 2>&1; then
    systemctl disable --now fail2ban >/dev/null 2>&1 || true
fi
echo "fail2ban is off; every ban is lifted."`, executor.Options{})
}

// Unban lifts a ban.
func (d *Deployer) Unban(ctx context.Context, w io.Writer, jail, ip string) error {
	if net.ParseIP(ip) == nil || !regexp.MustCompile(`^[a-z0-9_-]{1,40}$`).MatchString(jail) {
		return fmt.Errorf("invalid jail or address")
	}
	return d.run(ctx, w, fmt.Sprintf("fail2ban-client set %s unbanip %s", shell.Quote(jail), shell.Quote(ip)), executor.Options{})
}

// SetAutoUpdates turns Ubuntu's automatic security updates on or off, and
// whether the server may reboot at 04:00 when an update needs it.
func (d *Deployer) SetAutoUpdates(ctx context.Context, w io.Writer, on, reboot bool) error {
	if !on {
		step(w, "Turning automatic security updates off")
		return d.run(ctx, w, `cat > /etc/apt/apt.conf.d/20auto-upgrades <<'EOF'
APT::Periodic::Update-Package-Lists "1";
APT::Periodic::Unattended-Upgrade "0";
EOF
rm -f /etc/apt/apt.conf.d/52skiff-reboot
echo "Security updates are no longer installed automatically."`, executor.Options{})
	}
	step(w, "Automatic security updates")
	rb := `rm -f /etc/apt/apt.conf.d/52skiff-reboot
echo "The server won't reboot by itself; the Security page says when an update needs a reboot."`
	if reboot {
		rb = `cat > /etc/apt/apt.conf.d/52skiff-reboot <<'EOF'
// Managed by Skiff (Security page)
Unattended-Upgrade::Automatic-Reboot "true";
Unattended-Upgrade::Automatic-Reboot-Time "04:00";
EOF
echo "When an update needs it, the server reboots at 04:00 (server time)."`
	}
	return d.run(ctx, w, pkgsInstalledFn+`export DEBIAN_FRONTEND=noninteractive
if ! pkgs_installed unattended-upgrades; then
    apt_update
    apt_install unattended-upgrades
fi
cat > /etc/apt/apt.conf.d/20auto-upgrades <<'EOF'
APT::Periodic::Update-Package-Lists "1";
APT::Periodic::Unattended-Upgrade "1";
EOF
systemctl enable --now unattended-upgrades >/dev/null 2>&1 || true
`+rb+`
echo "Security updates install automatically every day."`, executor.Options{})
}

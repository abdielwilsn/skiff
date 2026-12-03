package laravel

import (
	"context"
	"fmt"
	"io"
	"strings"

	"skiff/internal/executor"
	"skiff/internal/store"
)

// MaxCommandLen bounds what can be submitted from the Commands page.
const MaxCommandLen = 4000

// RunCommand runs an ad-hoc command (e.g. "php artisan migrate --force") in
// the site's directory as the site user, with the site's PHP and Node.js first
// on PATH, the same environment the deploy script gets. Commands can't prompt:
// stdin is empty, so confirmation questions get their default answer (no).
func (d *Deployer) RunCommand(ctx context.Context, w io.Writer, site store.Site, command string) error {
	command = strings.TrimSpace(command)
	if command == "" {
		return fmt.Errorf("empty command")
	}
	for _, line := range strings.Split(command, "\n") {
		fmt.Fprintf(w, "$ %s\n", line)
	}
	fmt.Fprintln(w)
	env := []string{
		"SKIFF_SITE_PATH=" + SitePath(site.Domain) + "/current",
		"SKIFF_BRANCH=" + site.Branch,
		"SKIFF_DOMAIN=" + site.Domain,
		"SKIFF_PHP=" + site.PHPVersion,
		"SKIFF_NODE=" + site.NodeVersion,
		"SKIFF_PYTHON=" + site.PythonVersion,
		"COMPOSER_NO_INTERACTION=1",
		"NPM_CONFIG_UPDATE_NOTIFIER=false",
	}
	if site.IsPython() {
		// Same settings the app gets (systemd loads .env for it).
		command = "if [ -f .env ]; then set -a; . ./.env; set +a; fi\n" + command
	}
	script := locate(site.Domain) + "cd \"$APP\" 2>/dev/null || { echo \"The site hasn't been deployed yet.\" >&2; exit 1; }\nset -eo pipefail\n" +
		withGo(site, withRust(site, withPython(site, withPHP(site.PHPVersion, withNode(site.NodeVersion, command)))))
	return d.Exec.Run(ctx, script, executor.Options{User: SiteUser, Env: env, Stdin: strings.NewReader("")}, w)
}

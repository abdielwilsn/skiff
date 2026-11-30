package laravel

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"skiff/internal/executor"
	"skiff/internal/store"
)

func TestEnvForDomainChange(t *testing.T) {
	in := strings.Join([]string{
		"APP_NAME=Krave",
		"APP_URL=https://app.krave.ng",
		"SESSION_DOMAIN=.app.krave.ng",
		"SANCTUM_STATEFUL_DOMAINS=app.krave.ng,admin.krave.ng",
		"MAIL_FROM_ADDRESS=hello@app.krave.ng",
		"DB_DATABASE=/home/skiff/app.krave.ng/shared/database/database.sqlite",
		"FRONTEND_URL=https://myapp.krave.ng",
		"# a comment about app.krave.ng",
	}, "\n")
	out, changed := EnvForDomainChange(in, "app.krave.ng", "use.krave.ng", "http")
	want := strings.Join([]string{
		"APP_NAME=Krave",
		"APP_URL=http://use.krave.ng",
		"SESSION_DOMAIN=.use.krave.ng",
		"SANCTUM_STATEFUL_DOMAINS=use.krave.ng,admin.krave.ng",
		"MAIL_FROM_ADDRESS=hello@app.krave.ng",                                 // mail keeps its address
		"DB_DATABASE=/home/skiff/use.krave.ng/shared/database/database.sqlite", // the file moved with the site
		"FRONTEND_URL=https://myapp.krave.ng",                                  // another domain that merely contains it
		"# a comment about app.krave.ng",
	}, "\n")
	if out != want {
		t.Errorf("got:\n%s\nwant:\n%s", out, want)
	}
	if got := strings.Join(changed, ","); got != "APP_URL,SESSION_DOMAIN,SANCTUM_STATEFUL_DOMAINS,DB_DATABASE" {
		t.Errorf("changed: %s", got)
	}
}

// failFirst fails the first script containing marker and records the rest.
type failFirst struct {
	marker  string
	scripts []string
}

func (f *failFirst) Run(_ context.Context, script string, _ executor.Options, _ io.Writer) error {
	f.scripts = append(f.scripts, script)
	if strings.Contains(script, f.marker) {
		return errors.New("exit status 1")
	}
	return nil
}

// When the move can't happen (the new folder exists), nothing is stopped or
// moved.
func TestMoveSiteChecksFirst(t *testing.T) {
	f := &failFirst{marker: "already exists"}
	d := &Deployer{Exec: f}
	site := store.Site{Domain: "app.krave.ng", Kind: store.KindLaravel, PHPVersion: "8.4", WorkerCount: 2}
	if err := d.MoveSite(context.Background(), io.Discard, site, "use.krave.ng"); err == nil {
		t.Fatal("expected the check to fail")
	}
	if len(f.scripts) != 1 {
		t.Fatalf("ran %d scripts after a failed check", len(f.scripts))
	}

	// A good move stops processes, moves the folder and leaves the link.
	f = &failFirst{marker: "\x00never"}
	d = &Deployer{Exec: f}
	if err := d.MoveSite(context.Background(), io.Discard, site, "use.krave.ng"); err != nil {
		t.Fatal(err)
	}
	all := strings.Join(f.scripts, "\n----\n")
	for _, want := range []string{
		"P=skiff-app.krave.ng",                             // the old units stop
		`mv -T -- "$OLD" "$NEW"`, `ln -s -- "$NEW" "$OLD"`, // folder moves, link stays
		"/var/lib/skiff/repos/use.krave.ng", // git cache follows
		`-lname "$OLD/*"`,                   // releases' links repointed
	} {
		if !strings.Contains(all, want) {
			t.Errorf("move lacks %q", want)
		}
	}
	for _, bad := range []string{"..", "a/b", "x y", "$(id)"} {
		if err := d.MoveSite(context.Background(), io.Discard, site, bad); err == nil {
			t.Errorf("moved to %q", bad)
		}
	}
}

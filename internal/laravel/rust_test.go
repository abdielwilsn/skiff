package laravel

import (
	"bytes"
	"context"
	"os/exec"
	"strings"
	"testing"

	"skiff/internal/store"
)

var rustSite = store.Site{ID: 5, Domain: "rs.example.com", Repo: "o/rs", Branch: "main", PHPVersion: "8.4",
	Kind: store.KindRust, NodeVersion: "24", Port: 4105, WorkerCount: 2, WorkerOptions: "redis --tries=3", Scheduler: true,
	StartCommand: FrameworkByID("laravel-rust").Start, DeployScript: FrameworkByID("laravel-rust").DeployScript()}

func TestRustPresets(t *testing.T) {
	for _, id := range []string{"laravel-rust", "rust"} {
		f := FrameworkByID(id)
		if f.ID != id || f.Kind != store.KindRust || f.Start != "bin/app" || f.DeployScript() != DefaultRustDeployScript {
			t.Errorf("%s preset = %+v", id, f)
		}
	}
	for _, want := range []string{"cargo build --release $LOCKED", "cp \"$BIN\" bin/app", "bin/app migrate --force", "npm run build"} {
		if !strings.Contains(DefaultRustDeployScript, want) {
			t.Errorf("Rust deploy script missing %q", want)
		}
	}
	if ResetDeployScript(rustSite) != DefaultRustDeployScript {
		t.Error("Reset to default should give a Rust site the Rust script")
	}
}

func TestRustNginxConfig(t *testing.T) {
	c := NginxConfig(rustSite)
	for _, want := range []string{"proxy_pass http://127.0.0.1:4105;", "alias /home/skiff/rs.example.com/current/public/build/;", "location @app", "proxy_set_header Upgrade"} {
		if !strings.Contains(c, want) {
			t.Errorf("rust nginx config missing %q:\n%s", want, c)
		}
	}
}

func TestDeployRustApp(t *testing.T) {
	rec := &recorder{}
	if err := (&Deployer{Exec: rec}).Deploy(context.Background(), &bytes.Buffer{}, rustSite, "", nil); err != nil {
		t.Fatal(err)
	}
	all := strings.Join(rec.scripts, "\n----\n")
	stdin := strings.Join(rec.stdin, "\n----\n")
	for _, want := range []string{
		"static.rust-lang.org/rustup/dist", "rustup-init.sha256", "--default-toolchain stable", // toolchain
		"CARGO_TARGET_DIR=/home/skiff/rs.example.com/shared/.cargo-target", "CARGO_HOME=/home/skiff/.cargo",
		"export PATH=/opt/skiff/rust/bin:$PATH", "CARGO_BUILD_JOBS", "cargo build --release",
		`grep -qs 'laravel-rust' Cargo.toml`, "Generating APP_KEY", `ln -s "$SH/storage" storage`, // Laravel Rust
		"ExecStart=$APP/bin/app queue:work redis --tries=3", "ExecStart=$APP/bin/app schedule:run", // queue
		"bin/app schedule:interrupt", "skiff-rs.example.com-app.service", "http://127.0.0.1:4105/",
	} {
		if !strings.Contains(all, want) {
			t.Errorf("rust deploy scripts missing %q", want)
		}
	}
	for _, want := range []string{
		"export APP_BASE_PATH=/home/skiff/rs.example.com/current",
		"export SERVER_HOST=127.0.0.1 SERVER_PORT=$PORT\nexec bin/app",
		"/opt/skiff/rust/bin",
	} {
		if !strings.Contains(stdin, want) {
			t.Errorf("rust deploy inputs missing %q", want)
		}
	}
	if strings.Contains(all, "php artisan") || strings.Contains(all, "-fpm reload") || strings.Contains(all, "uv python install") {
		t.Error("a Rust app deploy must not run PHP or install Python")
	}
}

func TestRustCommandsGetToolchain(t *testing.T) {
	rec := &recorder{}
	if err := (&Deployer{Exec: rec}).RunCommand(context.Background(), &bytes.Buffer{}, rustSite, "cargo --version"); err != nil {
		t.Fatal(err)
	}
	if s := rec.scripts[0]; !strings.Contains(s, "CARGO_TARGET_DIR=") || !strings.Contains(s, "/opt/skiff/rust/bin") {
		t.Errorf("command script lacks the Rust toolchain:\n%s", s)
	}
	// Plain sites are left alone.
	rec = &recorder{}
	_ = (&Deployer{Exec: rec}).RunCommand(context.Background(), &bytes.Buffer{}, djangoSite, "true")
	if strings.Contains(rec.scripts[0], "CARGO") {
		t.Error("a Python site's commands got Rust's environment")
	}
}

func TestRustQueueOnlyWhenWanted(t *testing.T) {
	rec := &recorder{}
	site := rustSite
	site.WorkerCount, site.Scheduler = 0, false
	if err := (&Deployer{Exec: rec}).RefreshRustQueue(context.Background(), &bytes.Buffer{}, site); err != nil || len(rec.scripts) != 0 {
		t.Errorf("queue refreshed with nothing to run: %v %d", err, len(rec.scripts))
	}
	if err := (&Deployer{Exec: rec}).RefreshRustQueue(context.Background(), &bytes.Buffer{}, djangoSite); err != nil || len(rec.scripts) != 0 {
		t.Error("a Python site's queue was refreshed")
	}
}

func TestRustScriptsParse(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("no bash")
	}
	for name, script := range map[string]string{
		"ensure": ensureRustScript,
		"deploy": rustEnv(rustSite) + DefaultRustDeployScript,
	} {
		cmd := exec.Command("bash", "-n")
		cmd.Stdin = strings.NewReader(script)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Errorf("%s script doesn't parse: %v\n%s", name, err, out)
		}
	}
}

func TestRustBinaryFromCargoJSON(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("no bash")
	}
	// The sed in the deploy script, on cargo's JSON messages: a build
	// script (executable null), then the app.
	msgs := `{"reason":"compiler-artifact","target":{"kind":["custom-build"]},"executable":null,"fresh":true}
{"reason":"compiler-artifact","target":{"kind":["bin"],"name":"example-app"},"executable":"/t/release/example-app","fresh":false}
{"reason":"build-finished","success":true}`
	cmd := exec.Command("bash", "-c", `sed -n 's/.*"executable":"\([^"]*\)".*/\1/p' | tail -n 1`)
	cmd.Stdin = strings.NewReader(msgs)
	out, err := cmd.Output()
	if err != nil || strings.TrimSpace(string(out)) != "/t/release/example-app" {
		t.Errorf("binary = %q (%v)", out, err)
	}
}

func TestDetectFramework(t *testing.T) {
	files := map[string]map[string]string{
		"laravel":      {"artisan": "", "composer.json": "{}", "package.json": `{"devDependencies":{"vite":"7"}}`},
		"laravel-rust": {"Cargo.toml": "[dependencies]\nlaravel-rust = { version = \"0.1\", features = [\"database-postgres\"] }", "package.json": "{}"},
		"rust":         {"Cargo.toml": "[dependencies]\naxum = \"0.8\""},
		"go":           {"go.mod": "module example.com/app\n\ngo 1.25\n", "main.go": "package main"},
		"django":       {"manage.py": "", "requirements.txt": "Django"},
		"fastapi":      {"pyproject.toml": "dependencies = [\"fastapi\", \"uvicorn\"]"},
		"flask":        {"requirements.txt": "Flask==3\n"},
		"python":       {"requirements.txt": "requests"},
		"nextjs":       {"package.json": `{"dependencies":{"next":"16","react":"19"}}`},
		"nuxt":         {"package.json": `{"dependencies":{"nuxt":"4"}}`},
		"sveltekit":    {"package.json": `{"devDependencies":{"@sveltejs/kit":"2","vite":"7"}}`},
		"astro-ssr":    {"package.json": `{"dependencies":{"astro":"5","@astrojs/node":"9"}}`},
		"astro":        {"package.json": `{"dependencies":{"astro":"5"}}`},
		"vite":         {"package.json": `{"devDependencies":{"vite":"7","react":"19"}}`},
		"node":         {"package.json": `{"dependencies":{"express":"5"}}`},
		"html":         {"index.html": "<!doctype html>"},
		"":             {"README.md": "hi"},
	}
	for want, repo := range files {
		var names []string
		for n := range repo {
			names = append(names, n)
		}
		got := DetectFramework(names, func(n string) string { return repo[n] })
		if got != want {
			t.Errorf("DetectFramework(%v) = %q, want %q", names, got, want)
		}
		if got != "" && FrameworkByID(got).ID != got {
			t.Errorf("%q isn't a preset", got)
		}
	}
}

var goSite = store.Site{ID: 6, Domain: "go.example.com", Repo: "o/go", Branch: "main", PHPVersion: "8.4",
	Kind: store.KindGo, Port: 4106, StartCommand: FrameworkByID("go").Start, DeployScript: FrameworkByID("go").DeployScript()}

func TestDeployGoApp(t *testing.T) {
	if f := FrameworkByID("go"); f.Kind != store.KindGo || f.Start != "bin/app" || f.DeployScript() != DefaultGoDeployScript || ResetDeployScript(goSite) != DefaultGoDeployScript {
		t.Errorf("go preset = %+v", f)
	}
	rec := &recorder{}
	if err := (&Deployer{Exec: rec}).Deploy(context.Background(), &bytes.Buffer{}, goSite, "", nil); err != nil {
		t.Fatal(err)
	}
	all := strings.Join(rec.scripts, "\n----\n")
	stdin := strings.Join(rec.stdin, "\n----\n")
	for _, want := range []string{
		"https://go.dev/dl/?mode=json", "golang.google.cn", "https://dl.google.com/go/$FILE", "sha256sum", // toolchain
		"export PATH=/opt/skiff/go/bin:/home/skiff/go/bin:$PATH", "GOCACHE=/home/skiff/go.example.com/shared/.go-build", "GOTOOLCHAIN=auto",
		`go build -trimpath -ldflags "-s -w" -o bin/app "$PKG"`, "skiff-go.example.com-app.service", "http://127.0.0.1:4106/",
	} {
		if !strings.Contains(all, want) {
			t.Errorf("go deploy scripts missing %q", want)
		}
	}
	for _, want := range []string{`export GIN_MODE="${GIN_MODE:-release}"`, "exec bin/app", "proxy_pass http://127.0.0.1:4106;"} {
		if !strings.Contains(stdin, want) {
			t.Errorf("go deploy inputs missing %q", want)
		}
	}
	if strings.Contains(all, "php artisan") || strings.Contains(all, "rustup") || strings.Contains(stdin, "SERVER_PORT") {
		t.Error("a Go deploy ran PHP or Rust bits")
	}
	if !goSite.Compiled() || !goSite.HasApp() || goSite.HasQueue() || goSite.KindLabel() != "Go app" {
		t.Error("Go site kind helpers are wrong")
	}
}

func TestGoScriptsParse(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("no bash")
	}
	for name, script := range map[string]string{"ensure": ensureGoScript, "deploy": goEnv(goSite) + DefaultGoDeployScript} {
		cmd := exec.Command("bash", "-n")
		cmd.Stdin = strings.NewReader(script)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Errorf("%s script doesn't parse: %v\n%s", name, err, out)
		}
	}
}

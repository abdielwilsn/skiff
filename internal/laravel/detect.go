package laravel

import (
	"encoding/json"
	"slices"
	"strings"
)

// DetectFramework guesses a repository's preset (a Frameworks id) from the
// names of its top-level files, reading a few of them with read (which
// returns "" for a file it can't read). It returns "" when it can't tell.
// The order matters: Laravel and Laravel Rust apps have a package.json too.
func DetectFramework(files []string, read func(name string) string) string {
	has := func(name string) bool { return slices.Contains(files, name) }
	switch {
	case has("artisan") && has("composer.json"):
		return "laravel"
	case has("Cargo.toml"):
		if strings.Contains(read("Cargo.toml"), "laravel-rust") {
			return "laravel-rust"
		}
		return "rust"
	case has("go.mod"):
		return "go"
	case has("manage.py"):
		return "django"
	case has("pyproject.toml") || has("requirements.txt") || has("uv.lock"):
		deps := strings.ToLower(read("pyproject.toml") + "\n" + read("requirements.txt"))
		switch {
		case strings.Contains(deps, "django"):
			return "django"
		case strings.Contains(deps, "fastapi"):
			return "fastapi"
		case strings.Contains(deps, "flask"):
			return "flask"
		}
		return "python"
	case has("package.json"):
		return detectJS(read("package.json"))
	case has("index.html"):
		return "html"
	}
	return ""
}

func detectJS(pkgJSON string) string {
	var pkg struct {
		Dependencies    map[string]string `json:"dependencies"`
		DevDependencies map[string]string `json:"devDependencies"`
	}
	_ = json.Unmarshal([]byte(pkgJSON), &pkg)
	dep := func(name string) bool {
		_, a := pkg.Dependencies[name]
		_, b := pkg.DevDependencies[name]
		return a || b
	}
	switch {
	case dep("next"):
		return "nextjs"
	case dep("nuxt"):
		return "nuxt"
	case dep("@sveltejs/kit"):
		return "sveltekit"
	case dep("@remix-run/node") || dep("@react-router/node") || dep("@react-router/serve"):
		return "remix"
	case dep("astro") && dep("@astrojs/node"):
		return "astro-ssr"
	case dep("astro"):
		return "astro"
	case dep("react-scripts"):
		return "cra"
	case dep("express") || dep("fastify") || dep("@nestjs/core") || dep("hono") || dep("koa"):
		return "node"
	case dep("vite"):
		return "vite"
	}
	return "node"
}

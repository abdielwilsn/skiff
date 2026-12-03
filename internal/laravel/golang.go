package laravel

import (
	"context"
	"fmt"
	"io"
	"strings"

	"skiff/internal/executor"
	"skiff/internal/store"
)

// Go apps are compiled on the server with the latest stable Go, downloaded
// from dl.google.com (checksum-verified against go.dev's index, or its
// official mirror golang.google.cn) into
// /opt/skiff/go the first time a Go site deploys, and checked for updates at
// most once a week. A go.mod that asks for a newer Go gets it through Go's
// own toolchain switching (GOTOOLCHAIN=auto), verified by Go's checksum
// database and kept in the module cache.
//
// Each site keeps its build cache between deploys (shared/.go-build), so a
// deploy recompiles only what changed; downloaded modules are shared by all
// sites in the site user's ~/go. The release gets the binary as bin/app.

const (
	goDir     = "/opt/skiff/go"
	goBin     = goDir + "/bin"
	siteGoDir = SitesRoot + "/go" // the site user's GOPATH: the module cache
)

// goBuildCache is the site's Go build cache, kept between deploys.
func goBuildCache(domain string) string { return SitePath(domain) + "/shared/.go-build" }

const ensureGoScript = `
DIR="{{DIR}}"
STAMP="$DIR.checked"

# cgo (e.g. SQLite drivers) needs a C compiler; python3 reads go.dev's index.
missing=""
command -v cc >/dev/null 2>&1 || missing="$missing build-essential"
command -v python3 >/dev/null 2>&1 || missing="$missing python3-minimal"
if [ -n "$missing" ]; then
    echo "==> Installing build tools:$missing"
    export DEBIAN_FRONTEND=noninteractive
    apt-get update -qq
    apt-get install -y -qq $missing >/dev/null
fi

if [ ! -x "$DIR/bin/go" ] || [ -z "$(find "$STAMP" -mtime -7 2>/dev/null)" ]; then
    case "$(uname -m)" in
        x86_64) ARCH=amd64 ;;
        aarch64) ARCH=arm64 ;;
        *) echo "Unsupported CPU architecture: $(uname -m)" >&2; exit 1 ;;
    esac
    # The newest stable release for this CPU, and its checksum, from go.dev's
    # index (or Google's official mirror of it, where go.dev is unreachable).
    LATEST=""
    for INDEX in 'https://go.dev/dl/?mode=json' 'https://golang.google.cn/dl/?mode=json'; do
        LATEST="$(curl -fsSL --connect-timeout 15 --max-time 60 --retry 2 "$INDEX" 2>/dev/null | python3 -c '
import json, sys
arch = sys.argv[1]
for rel in json.load(sys.stdin):
    if not rel.get("stable"):
        continue
    for f in rel["files"]:
        if f["os"] == "linux" and f["arch"] == arch and f["kind"] == "archive":
            print(rel["version"], f["filename"], f["sha256"])
            sys.exit(0)
' "$ARCH" 2>/dev/null)" || true
        [ -n "$LATEST" ] && break
    done
    read -r VERSION FILE SHA <<<"$LATEST"
    HAVE="$(head -n 1 "$DIR/VERSION" 2>/dev/null || true)"
    if [ -z "$VERSION" ]; then
        if [ -x "$DIR/bin/go" ]; then
            echo "Couldn't reach go.dev to check for a newer Go; keeping ${HAVE#go}"
        else
            echo "Couldn't read the list of Go releases from go.dev or golang.google.cn" >&2; exit 1
        fi
    elif [ "$VERSION" != "$HAVE" ]; then
        echo "==> Installing Go ${VERSION#go}${HAVE:+ (was ${HAVE#go})}"
        TMP="$(mktemp -d)"
        trap 'rm -rf "$TMP"' EXIT
        curl -fsSL --connect-timeout 15 --retry 3 --retry-all-errors "https://dl.google.com/go/$FILE" -o "$TMP/$FILE"
        GOT="$(sha256sum "$TMP/$FILE" | awk '{print $1}')"
        [ "$GOT" = "$SHA" ] || { echo "Go download checksum mismatch" >&2; exit 1; }
        rm -rf "$DIR.next"
        mkdir -p "$DIR.next"
        tar -xzf "$TMP/$FILE" -C "$DIR.next" --strip-components=1 --no-same-owner
        chown -R root:root "$DIR.next"
        chmod -R go+rX,go-w "$DIR.next"
        rm -rf "$DIR.old"
        if [ -d "$DIR" ]; then mv "$DIR" "$DIR.old"; fi
        mv "$DIR.next" "$DIR"
        rm -rf "$DIR.old"
    fi
    touch "$STAMP"
fi
"$DIR/bin/go" version
`

// EnsureGo installs the latest stable Go if needed, checking for a new
// release at most once a week.
func (d *Deployer) EnsureGo(ctx context.Context, w io.Writer) error {
	step(w, "Checking Go")
	if err := d.run(ctx, w, strings.ReplaceAll(ensureGoScript, "{{DIR}}", goDir), executor.Options{}); err != nil {
		return fmt.Errorf("install Go: %w", err)
	}
	return nil
}

// goEnv is the environment a Go site's deploy script and commands run with.
func goEnv(site store.Site) string {
	return fmt.Sprintf(`export PATH=%[1]s:%[2]s/bin:$PATH
export GOPATH=%[2]s GOCACHE=%[3]s GOTOOLCHAIN=auto GOFLAGS="${GOFLAGS:-} -buildvcs=false"
mkdir -p "$GOPATH" "$GOCACHE" 2>/dev/null || true
`, goBin, siteGoDir, goBuildCache(site.Domain))
}

// withGo prepares a script for a Go site (other sites: unchanged).
func withGo(site store.Site, script string) string {
	if !site.IsGo() {
		return script
	}
	return goEnv(site) + script
}

// DefaultGoDeployScript builds the front end (if any) and the app's main
// package into bin/app.
const DefaultGoDeployScript = `# Runs as the "skiff" user inside the new release, with Go (and Node.js, if
# this site has a version) on PATH. Any failing command stops the deploy.
# Available: $SKIFF_SITE_PATH $SKIFF_BRANCH $SKIFF_DOMAIN $SKIFF_SHARED_PATH
#
# The build cache ($GOCACHE) is kept between deploys, so only what changed is
# recompiled.

# Front end, if there is one.
if [ -f package.json ] && command -v npm >/dev/null 2>&1; then
    if [ -f package-lock.json ]; then npm ci; else npm install; fi
    if node -e "process.exit(require('./package.json').scripts?.build ? 0 : 1)"; then
        npm run build
    fi
fi

# The main package: the repository root, or the first one under cmd/.
# Set PKG yourself to pick another, e.g. PKG=./cmd/api
PKG=""
if grep -qs '^package main' ./*.go; then
    PKG=.
else
    PKG="$(go list -f '{{if eq .Name "main"}}{{.ImportPath}}{{end}}' ./cmd/... 2>/dev/null | head -n 1)"
fi
[ -n "$PKG" ] || { echo "No main package at the repository root or under cmd/. Set PKG in the deploy script." >&2; exit 1; }

echo "Building $PKG with $(go version | cut -d' ' -f3)"
go build -trimpath -ldflags "-s -w" -o bin/app "$PKG"
echo "Built bin/app ($(du -h bin/app | cut -f1))"
`

package laravel

import (
	"context"
	"fmt"
	"io"
	"strings"

	"skiff/internal/executor"
	"skiff/internal/store"
)

// Rust apps are compiled on the server with the stable toolchain, installed by
// rustup (checksum-verified) into /opt/skiff/rust the first time a Rust site
// deploys and updated at most once a week. The toolchain is root-owned; sites
// only read it, and run its cargo and rustc directly rather than through
// rustup's proxies, so a rust-toolchain.toml in a repository can't make the
// site user download toolchains.
//
// Each site keeps one target/ folder between deploys (shared/.cargo-target),
// so a deploy recompiles only what changed; the release gets just the binary,
// as bin/app. Crates downloaded from crates.io are shared by all sites in the
// site user's ~/.cargo.
//
// Laravel Rust (https://laravel.com/rust) apps are Rust apps whose Cargo.toml
// depends on laravel-rust: their binary also runs migrate, queue:work and
// schedule:run, which Skiff wires up like Laravel's.

const (
	rustDir     = "/opt/skiff/rust"
	rustupHome  = rustDir + "/rustup"
	rustBin     = rustDir + "/bin" // link to the stable toolchain's bin/
	rustCargo   = rustDir + "/cargo"
	siteCargo   = SitesRoot + "/.cargo" // the site user's crate downloads
	rustBinPath = "bin/app"             // where Rust and Go deploy scripts put the app
)

// rustTargetDir is the site's cargo target folder, kept between deploys.
func rustTargetDir(domain string) string { return SitePath(domain) + "/shared/.cargo-target" }

const ensureRustScript = `
DIR="{{DIR}}"
export RUSTUP_HOME="{{RUSTUP_HOME}}" CARGO_HOME="{{CARGO}}"
STAMP="$DIR/.updated"

# A C linker and the usual headers: most crates need cc, many need OpenSSL.
missing=""
command -v cc >/dev/null 2>&1 || missing="$missing build-essential"
command -v pkg-config >/dev/null 2>&1 || missing="$missing pkg-config"
[ -f /usr/include/openssl/ssl.h ] || missing="$missing libssl-dev"
if [ -n "$missing" ]; then
    echo "==> Installing build tools:$missing"
    export DEBIAN_FRONTEND=noninteractive
    apt-get update -qq
    apt-get install -y -qq $missing >/dev/null
fi

if [ ! -x "$CARGO_HOME/bin/rustup" ]; then
    echo "==> Installing Rust (rustup, stable toolchain)"
    case "$(uname -m)" in
        x86_64) TRIPLE=x86_64-unknown-linux-gnu ;;
        aarch64) TRIPLE=aarch64-unknown-linux-gnu ;;
        *) echo "Unsupported CPU architecture: $(uname -m)" >&2; exit 1 ;;
    esac
    BASE="https://static.rust-lang.org/rustup/dist/$TRIPLE"
    TMP="$(mktemp -d)"
    trap 'rm -rf "$TMP"' EXIT
    curl -fsSL --connect-timeout 15 --retry 3 --retry-all-errors "$BASE/rustup-init" -o "$TMP/rustup-init"
    curl -fsSL --connect-timeout 15 --retry 3 --retry-all-errors "$BASE/rustup-init.sha256" -o "$TMP/rustup-init.sha256"
    WANT="$(awk '{print $1; exit}' "$TMP/rustup-init.sha256")"
    GOT="$(sha256sum "$TMP/rustup-init" | awk '{print $1}')"
    [ -n "$WANT" ] && [ "$WANT" = "$GOT" ] || { echo "rustup checksum mismatch" >&2; exit 1; }
    chmod 755 "$TMP/rustup-init"
    mkdir -p "$DIR"
    "$TMP/rustup-init" -y -q --no-modify-path --profile minimal --default-toolchain stable >"$TMP/log" 2>&1 \
        || { cat "$TMP/log" >&2; exit 1; }
    touch "$STAMP"
    CHANGED=1
elif [ -z "$(find "$STAMP" -mtime -7 2>/dev/null)" ]; then
    echo "==> Updating Rust (stable; checked once a week)"
    "$CARGO_HOME/bin/rustup" update stable --no-self-update 2>&1 | grep -v '^info: ' || true
    touch "$STAMP"
    CHANGED=1
fi

TC="$("$CARGO_HOME/bin/rustup" toolchain list | awk '/^stable/ {print $1; exit}')"
[ -n "$TC" ] || { echo "The stable Rust toolchain isn't installed." >&2; exit 1; }
ln -sfn "$RUSTUP_HOME/toolchains/$TC/bin" "$DIR/bin.next"
mv -Tf "$DIR/bin.next" "$DIR/bin"
if [ "${CHANGED:-0}" = 1 ]; then
    chown -R root:root "$DIR"
    chmod -R go+rX,go-w "$DIR"
fi
"$DIR/bin/rustc" --version
"$DIR/bin/cargo" --version

# Compiling needs memory: rustc on a 1 GB server without swap gets killed.
mem=$(awk '/^MemTotal/ {m=$2} /^SwapTotal/ {s=$2} END {print int((m+s)/1024)}' /proc/meminfo)
if [ "$mem" -lt 2000 ]; then
    echo "Warning: this server has ${mem} MB of memory and swap. Compiling Rust can need 2 GB or more;"
    echo "if the build is killed, add swap (2-4 GB) or use a bigger server."
fi
`

// EnsureRust installs the build tools and the stable Rust toolchain if
// needed, and updates the toolchain at most once a week.
func (d *Deployer) EnsureRust(ctx context.Context, w io.Writer) error {
	step(w, "Checking Rust")
	script := strings.NewReplacer("{{DIR}}", rustDir, "{{RUSTUP_HOME}}", rustupHome, "{{CARGO}}", rustCargo).Replace(ensureRustScript)
	if err := d.run(ctx, w, script, executor.Options{}); err != nil {
		return fmt.Errorf("install Rust: %w", err)
	}
	return nil
}

// rustEnv is the environment a Rust site's deploy script and commands run
// with: the toolchain on PATH, the shared crate cache, the site's own target
// folder, and as many parallel compile jobs as memory allows (about 1.5 GB
// each), so a small server builds slowly instead of running out of memory.
func rustEnv(site store.Site) string {
	return fmt.Sprintf(`export PATH=%[1]s:$PATH
export CARGO_HOME=%[2]s CARGO_TARGET_DIR=%[3]s CARGO_TERM_COLOR=never CARGO_INCREMENTAL=0
if [ -z "${CARGO_BUILD_JOBS:-}" ]; then
    _avail=$(awk '/^MemAvailable/ {m=$2} /^SwapFree/ {s=$2} END {print int((m+s/2)/1536000)}' /proc/meminfo)
    _cpus=$(nproc)
    [ "$_avail" -ge 1 ] 2>/dev/null || _avail=1
    [ "$_avail" -le "$_cpus" ] || _avail=$_cpus
    export CARGO_BUILD_JOBS=$_avail
fi
mkdir -p "$CARGO_HOME" "$CARGO_TARGET_DIR" 2>/dev/null || true
# A new compiler can't reuse the old one's build cache: start it afresh.
_rv="$(rustc --version 2>/dev/null || true)"
if [ -n "$_rv" ] && [ -w "$CARGO_TARGET_DIR" ] && [ "$(cat "$CARGO_TARGET_DIR/.skiff-rustc" 2>/dev/null)" != "$_rv" ]; then
    if [ -d "$CARGO_TARGET_DIR/release" ]; then echo "Rust was updated ($_rv); rebuilding from scratch"; fi
    find "$CARGO_TARGET_DIR" -mindepth 1 -maxdepth 1 ! -name .skiff-rustc -exec rm -rf -- {} +
    echo "$_rv" > "$CARGO_TARGET_DIR/.skiff-rustc"
fi
`, rustBin, siteCargo, rustTargetDir(site.Domain))
}

// withRust prepares a script for a Rust site (other sites: unchanged).
func withRust(site store.Site, script string) string {
	if !site.IsRust() {
		return script
	}
	return rustEnv(site) + script
}

// DefaultRustDeployScript builds the front end (if any) and the app, and
// copies the binary to bin/app. For Laravel Rust it also runs migrations,
// before the new release takes traffic.
const DefaultRustDeployScript = `# Runs as the "skiff" user inside the new release, with Rust (and Node.js,
# if this site has a version) on PATH. Any failing command stops the deploy.
# Available: $SKIFF_SITE_PATH $SKIFF_BRANCH $SKIFF_DOMAIN $SKIFF_SHARED_PATH
#
# $CARGO_TARGET_DIR is kept between deploys, so only what changed is
# recompiled. The first build of a project takes a few minutes.

# Front end, if there is one (Laravel Rust's Inertia + Vite, and friends).
if [ -f package.json ] && command -v npm >/dev/null 2>&1; then
    if [ -f package-lock.json ]; then npm ci; else npm install; fi
    if node -e "process.exit(require('./package.json').scripts?.build ? 0 : 1)"; then
        npm run build
    fi
fi

# Compile, and keep the app's binary as bin/app (what the start command runs).
# A package with several binaries: add --bin <name> to pick one.
LOCKED=""; [ -f Cargo.lock ] && LOCKED="--locked"
echo "Compiling with $CARGO_BUILD_JOBS parallel job(s)"
BIN="$(cargo build --release $LOCKED --message-format=json-render-diagnostics \
    | sed -n 's/.*"executable":"\([^"]*\)".*/\1/p' | tail -n 1)"
[ -n "$BIN" ] || { echo "cargo didn't build a binary. Is there a src/main.rs or a [[bin]] target?" >&2; exit 1; }
mkdir -p bin
cp "$BIN" bin/app
echo "Built $(basename "$BIN") ($(du -h bin/app | cut -f1)) as bin/app"

# Laravel Rust: migrations (compiled into the binary) before going live.
if grep -qs 'laravel-rust' Cargo.toml; then
    bin/app migrate --force
fi
`

// isLaravelRust is a shell test that's true in a Laravel Rust release.
const isLaravelRust = `grep -qs 'laravel-rust' Cargo.toml`

// RefreshRustQueue (re)starts a Rust app's queue workers and scheduler after
// a deploy or rollback, and tells a running sub-minute schedule to stop so
// the next minute's run uses the new binary.
func (d *Deployer) RefreshRustQueue(ctx context.Context, w io.Writer, site store.Site) error {
	if !site.IsRust() || (site.WorkerCount <= 0 && !site.Scheduler) {
		return nil
	}
	if err := d.ApplyLaravelProcesses(ctx, w, site); err != nil {
		return err
	}
	if site.Scheduler {
		script := locate(site.Domain) + `cd "$APP" && timeout 30 ` + rustBinPath + ` schedule:interrupt >/dev/null 2>&1 || true`
		_ = d.run(ctx, w, script, executor.Options{User: SiteUser})
	}
	return nil
}

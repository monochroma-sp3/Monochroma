#!/usr/bin/env bash
#
# Monochroma self-hosting setup.
#
# Prepares a fresh Ubuntu/Debian machine to build and run the full stack:
#   - Navidrome server (this repo, with the Tidal audio provider)
#   - Feishin web UI          (feishin/ -> built to feishin/out/web)
#   - Playlist transferer     (transferer/, port 8080)
#
# Navidrome talks to Tidal's API directly (core/tidal); there is no separate
# audio service. It installs toolchains, builds each component, writes config
# from the *.example templates, walks you through linking your Tidal account
# (`./navidrome tidal login`), and can install systemd services (Navidrome +
# transferer) so the whole stack runs on boot with no manual follow-up.
# Re-running is safe: existing pieces are detected and reused. Instances that
# still run the old hifi-api service get it retired, and its token.json is
# imported automatically.
#
# Usage:
#   ./setup.sh            # interactive, from the repo root
#   ./setup.sh --help
#
# NOTE: this is a homelab tool. Navidrome talks to Tidal with YOUR account; keep
# its token file (tidal_token.json in the data folder) private.

set -euo pipefail

# ---------------------------------------------------------------------------
# Config (override via environment, e.g. GO_VERSION=1.26.1 ./setup.sh)
# ---------------------------------------------------------------------------
GO_VERSION="${GO_VERSION:-1.26.0}"
# pnpm 11.x reads/writes its store index via the Node "node:sqlite" builtin,
# which only exists from Node 22.5+ (stable since 22.13) — Node 20 will crash
# with "Error [ERR_UNKNOWN_BUILTIN_MODULE]: No such built-in module: node:sqlite".
NODE_MAJOR="${NODE_MAJOR:-22}"
NODE_MIN_VERSION="${NODE_MIN_VERSION:-22.13.0}"
NAVIDROME_PORT="${NAVIDROME_PORT:-4533}"
TRANSFERER_PORT="${TRANSFERER_PORT:-8080}"
BUILD_TAGS="netgo,sqlite_fts5"

REPO_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
cd "$REPO_DIR"

# ---------------------------------------------------------------------------
# Pretty logging
# ---------------------------------------------------------------------------
if [ -t 1 ]; then
  BOLD=$'\033[1m'; DIM=$'\033[2m'; RED=$'\033[31m'; GRN=$'\033[32m'
  YLW=$'\033[33m'; BLU=$'\033[34m'; RST=$'\033[0m'
else
  BOLD=""; DIM=""; RED=""; GRN=""; YLW=""; BLU=""; RST=""
fi
step()  { echo; echo "${BOLD}${BLU}==>${RST} ${BOLD}$*${RST}"; }
info()  { echo "    $*"; }
ok()    { echo "    ${GRN}✓${RST} $*"; }
warn()  { echo "    ${YLW}!${RST} $*"; }
die()   { echo "${RED}✗ $*${RST}" >&2; exit 1; }
ask()   { # ask "prompt" "default" -> echoes answer
  local p="$1" d="${2:-}" a
  if [ -n "$d" ]; then read -r -p "    ${p} [${d}]: " a || true; echo "${a:-$d}"
  else read -r -p "    ${p}: " a || true; echo "$a"; fi
}
confirm() { # confirm "prompt" -> returns 0 for yes
  local a; a="$(ask "$1 (y/N)" "")"; [[ "$a" =~ ^[Yy] ]]
}

[[ "${1:-}" == "--help" || "${1:-}" == "-h" ]] && { grep '^#' "$0" | sed 's/^# \{0,1\}//;1d'; exit 0; }

# ---------------------------------------------------------------------------
# 0. Sanity checks
# ---------------------------------------------------------------------------
step "Checking environment"
[ -f "$REPO_DIR/go.mod" ] || die "Run this from the Monochroma repo root (go.mod not found)."
[ -d "$REPO_DIR/feishin" ] || warn "feishin/ not found — the web UI build will be skipped."

OS="$(uname -s)"
if [ "$OS" != "Linux" ]; then
  warn "This script targets Ubuntu/Debian Linux. Detected: $OS."
  warn "It will still try to build if the toolchains are already installed."
fi
APT=""
command -v apt-get >/dev/null 2>&1 && APT="apt-get"
SUDO=""
[ "$(id -u)" -ne 0 ] && command -v sudo >/dev/null 2>&1 && SUDO="sudo"
ok "Repo: $REPO_DIR"

pkg_install() { # install system packages if apt is available
  [ -n "$APT" ] || { warn "No apt-get; please install manually: $*"; return 0; }
  $SUDO $APT update -qq
  $SUDO $APT install -y "$@"
}

# ---------------------------------------------------------------------------
# 1. System prerequisites
# ---------------------------------------------------------------------------
step "Installing system prerequisites"
pkg_install git curl ca-certificates build-essential ffmpeg \
            python3 python3-venv python3-pip
ok "Base packages present (git, curl, build tools, ffmpeg, python3)"

# ---------------------------------------------------------------------------
# 2. Go toolchain (>= $GO_VERSION; apt is usually too old for this fork)
# ---------------------------------------------------------------------------
step "Ensuring Go $GO_VERSION"
need_go=1
if command -v go >/dev/null 2>&1; then
  have="$(go version | grep -oE '[0-9]+\.[0-9]+(\.[0-9]+)?' | head -1)"
  # crude semver compare good enough for major.minor
  if [ "$(printf '%s\n%s\n' "$GO_VERSION" "$have" | sort -V | head -1)" = "$GO_VERSION" ]; then
    ok "Go $have already installed"; need_go=0
  else
    warn "Go $have is older than required $GO_VERSION; installing newer Go."
  fi
fi
if [ "$need_go" -eq 1 ]; then
  arch="$(uname -m)"; case "$arch" in x86_64) garch=amd64;; aarch64|arm64) garch=arm64;; *) die "Unsupported arch: $arch";; esac
  tarball="go${GO_VERSION}.linux-${garch}.tar.gz"
  info "Downloading https://go.dev/dl/${tarball}"
  curl -fsSL "https://go.dev/dl/${tarball}" -o "/tmp/${tarball}"
  $SUDO rm -rf /usr/local/go
  $SUDO tar -C /usr/local -xzf "/tmp/${tarball}"
  export PATH="/usr/local/go/bin:$PATH"
  if ! grep -q '/usr/local/go/bin' "$HOME/.profile" 2>/dev/null; then
    echo 'export PATH=$PATH:/usr/local/go/bin' >> "$HOME/.profile"
  fi
  ok "Installed $(go version)"
fi
export PATH="/usr/local/go/bin:$PATH"

# ---------------------------------------------------------------------------
# 3. Node.js + pnpm
#
# Node is required for BOTH web UIs: Navidrome's own admin UI at /app (ui/,
# built with npm) and the Feishin client at / (feishin/, built with pnpm).
# ---------------------------------------------------------------------------
step "Ensuring Node.js >= v$NODE_MIN_VERSION (pnpm needs the node:sqlite builtin)"
node_satisfies_min() {
  command -v node >/dev/null 2>&1 || return 1
  local have; have="$(node -v | sed 's/^v//')"
  [ "$(printf '%s\n%s\n' "$NODE_MIN_VERSION" "$have" | sort -V | head -1)" = "$NODE_MIN_VERSION" ]
}
if ! node_satisfies_min; then
  if command -v node >/dev/null 2>&1; then
    warn "Node $(node -v) is older than required v$NODE_MIN_VERSION; installing Node $NODE_MAJOR.x."
  fi
  if [ -n "$APT" ]; then
    curl -fsSL "https://deb.nodesource.com/setup_${NODE_MAJOR}.x" | $SUDO bash -
    pkg_install nodejs
  else
    warn "Install Node.js >= v$NODE_MIN_VERSION manually, then re-run."
  fi
fi
if node_satisfies_min; then
  ok "Node $(node -v)"
else
  die "Node is still older than v$NODE_MIN_VERSION. Both web UIs need it to build;
    install Node >= v$NODE_MIN_VERSION manually and re-run."
fi

# pnpm via corepack (bundled with modern Node). Let corepack read the
# version pinned in feishin/package.json ("packageManager") rather than
# forcing "latest", so the build uses exactly the version the project
# expects.
if [ -d "$REPO_DIR/feishin" ]; then
  if command -v corepack >/dev/null 2>&1; then
    $SUDO corepack enable >/dev/null 2>&1 || corepack enable >/dev/null 2>&1 || true
  fi
  command -v pnpm >/dev/null 2>&1 || $SUDO npm install -g pnpm >/dev/null 2>&1 || true
  if command -v pnpm >/dev/null 2>&1 && pnpm_v="$(pnpm --version 2>/dev/null)" && [ -n "$pnpm_v" ]; then
    ok "pnpm $pnpm_v"
  else
    warn "pnpm did not report a version. If Node was just upgraded above, this" \
         "should resolve itself on the build step below; otherwise install" \
         "pnpm manually (https://pnpm.io/installation) and re-run."
  fi
fi

# ---------------------------------------------------------------------------
# 4. Build Navidrome's admin UI (served at /app)
#
# This MUST run before the Go build: ui/embed.go does `//go:embed build/*`, so
# the compiled binary bakes in whatever is in ui/build at build time. ui/build
# is gitignored, so a fresh clone has nothing there — skipping this step yields
# a server whose /app returns "404 page not found".
# ---------------------------------------------------------------------------
step "Building Navidrome's admin UI (ui/ -> ui/build, served at /app)"
(
  cd "$REPO_DIR/ui"
  if [ -f package-lock.json ]; then
    npm ci --no-audit --no-fund || npm install --no-audit --no-fund
  else
    npm install --no-audit --no-fund
  fi
  npm run build
) || die "Admin UI build failed. /app would return 404 without it."
[ -f "$REPO_DIR/ui/build/index.html" ] \
  || die "Expected ui/build/index.html after the admin UI build, but it is missing."
ok "Admin UI built (ui/build/index.html)"

# ---------------------------------------------------------------------------
# 5. Build the Feishin web UI (served at /)
# ---------------------------------------------------------------------------
if [ -d "$REPO_DIR/feishin" ]; then
  command -v pnpm >/dev/null 2>&1 \
    || die "pnpm not found, but feishin/ is present and needs it to build.
    Install pnpm (https://pnpm.io/installation) and re-run, or remove feishin/
    to serve Navidrome's own UI at / instead."
  step "Building the Feishin web UI"
  ( cd feishin && pnpm install --frozen-lockfile 2>/dev/null || pnpm install )
  ( cd feishin && pnpm build:web ) || die "Feishin web build failed."
  [ -f "$REPO_DIR/feishin/out/web/index.html" ] \
    || die "Expected feishin/out/web/index.html after the Feishin build, but it is missing."
  ok "Feishin web build at feishin/out/web"
else
  warn "feishin/ not found — Navidrome's own UI will be served at / instead."
fi

# ---------------------------------------------------------------------------
# 6. Build the Navidrome server
# ---------------------------------------------------------------------------
step "Building the Navidrome server (tags: $BUILD_TAGS)"
info "This can take a few minutes on first build (downloads Go modules)."
go build -tags="$BUILD_TAGS" -o navidrome . || die "Server build failed."
ok "Built ./navidrome"

# ---------------------------------------------------------------------------
# 7. Playlist transferer (transferer/, playlist import microservice)
# ---------------------------------------------------------------------------
if [ -d "$REPO_DIR/transferer" ]; then
  step "Setting up the playlist transferer (port $TRANSFERER_PORT)"
  (
    cd "$REPO_DIR/transferer"
    [ -d venv ] || python3 -m venv venv
    # shellcheck disable=SC1091
    . venv/bin/activate
    pip install -q --upgrade pip
    info "Installing transferer dependencies"
    pip install -q -r requirements.txt
  )
  ok "transferer dependencies installed (venv at transferer/venv)"

else
  warn "transferer/ not found — skipping the playlist importer."
fi

# ---------------------------------------------------------------------------
# 8. Configuration (navidrome.toml + .env.local from templates)
# ---------------------------------------------------------------------------
step "Configuration"
if [ ! -f "$REPO_DIR/navidrome.toml" ]; then
  cp navidrome.toml.example navidrome.toml
  server_name="$(ask 'Public name for your instance' 'Monochroma')"
  # Point the Feishin path at the freshly built UI, and set the transferer
  # URL to match the port this script is actually using.
  sed -i \
    -e "s#\"./feishin/out/web\"#\"$REPO_DIR/feishin/out/web\"#" \
    -e "s#http://localhost:8080/transfer#http://localhost:$TRANSFERER_PORT/transfer#" \
    navidrome.toml
  ok "Wrote navidrome.toml (edit it to enable LastFM, etc.)"
else
  ok "navidrome.toml already exists — leaving it as-is."
fi
if [ ! -f "$REPO_DIR/.env.local" ]; then
  cp .env.example .env.local
  ok "Wrote .env.local"
else
  ok ".env.local already exists — leaving it as-is."
fi

# ---------------------------------------------------------------------------
# 9. Tidal account (token file read by Navidrome itself)
# ---------------------------------------------------------------------------
step "Tidal account"
echo "    Navidrome streams from Tidal with YOUR account. You need a paid Tidal"
echo "    plan (HiFi/HiFi Plus for lossless); free accounts get 403 on playback."
echo "    An old hifi-api/token.json is imported automatically."
echo
# `tidal status` also performs the hifi-api token import, so upgrades keep
# their login without re-linking.
if ./navidrome -n tidal status >/dev/null 2>&1; then
  ok "Tidal token works — leaving it as-is."
elif confirm "Link your Tidal account now (opens a device login link)?"; then
  ./navidrome -n tidal login || warn "Login did not complete; re-run later: ./navidrome tidal login"
else
  warn "Skipped. Link it later with: ./navidrome tidal login"
fi

# Retire the hifi-api service left over from older versions of this script.
if command -v systemctl >/dev/null 2>&1 && [ -f /etc/systemd/system/hifi.service ]; then
  info "Found the old hifi.service (hifi-api) — Navidrome no longer needs it."
  if confirm "Stop, disable and remove hifi.service?"; then
    $SUDO systemctl disable --now hifi.service || true
    $SUDO rm -f /etc/systemd/system/hifi.service
    $SUDO systemctl daemon-reload
    ok "hifi.service removed. The hifi-api/ folder can be deleted once Tidal works."
  fi
fi

# ---------------------------------------------------------------------------
# 10. Optional: systemd services
# ---------------------------------------------------------------------------
if [ -n "$APT" ] && command -v systemctl >/dev/null 2>&1 && confirm "Install systemd services (Monochroma + transferer) to run on boot?"; then
  step "Installing systemd services"
  run_user="${SUDO_USER:-$(id -un)}"
  cat <<UNIT | $SUDO tee /etc/systemd/system/monochroma.service >/dev/null
[Unit]
Description=Monochroma (Navidrome) Service
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
User=$run_user
WorkingDirectory=$REPO_DIR
ExecStart=$REPO_DIR/navidrome
Restart=on-failure
RestartSec=5

[Install]
WantedBy=multi-user.target
UNIT
  units_installed="monochroma.service"
  if [ -d "$REPO_DIR/transferer" ]; then
    # Mirrors transferer/Dockerfile's CMD, binding 0.0.0.0 like Navidrome's own
    # port — the Feishin web UI calls /transfer directly from the end user's
    # browser (cross-origin), so this must NOT be loopback-only.
    cat <<UNIT | $SUDO tee /etc/systemd/system/transferer.service >/dev/null
[Unit]
Description=Monochroma Playlist Transferer
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
User=$run_user
WorkingDirectory=$REPO_DIR/transferer
EnvironmentFile=-$REPO_DIR/transferer/.env
# Put the venv's bin/ first: running gunicorn by absolute path does not
# activate the venv, so console scripts installed alongside it (yt-dlp) would
# otherwise be missing from a systemd unit's minimal PATH. ffmpeg comes from
# the system paths that follow.
Environment=PATH=$REPO_DIR/transferer/venv/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin
ExecStart=$REPO_DIR/transferer/venv/bin/gunicorn -b 0.0.0.0:$TRANSFERER_PORT -w 1 --worker-class gthread --threads 16 --timeout 600 app:app
Restart=on-failure
RestartSec=5

[Install]
WantedBy=multi-user.target
UNIT
    units_installed="$units_installed transferer.service"
  fi
  $SUDO systemctl daemon-reload
  # shellcheck disable=SC2086
  $SUDO systemctl enable --now $units_installed
  ok "Services installed and started ($units_installed)."
  info "Logs:  journalctl -u monochroma -f   |   journalctl -u transferer -f"
else
  info "Skipping systemd services."
fi

# ---------------------------------------------------------------------------
# 11. Done
# ---------------------------------------------------------------------------
step "Done"

transferer_run_line=""
transferer_tip="      - The playlist importer lives in transferer/ (see its app.py for how to run)."
if [ -d "$REPO_DIR/transferer" ]; then
  transferer_run_line="      2) ${BOLD}cd transferer && . venv/bin/activate && gunicorn -b 0.0.0.0:$TRANSFERER_PORT -w 1 --worker-class gthread --threads 16 --timeout 600 app:app${RST}
                                                             # playlist importer on :$TRANSFERER_PORT
"
  transferer_tip="      - Playlist importer running as transferer.service on :$TRANSFERER_PORT. It
        must stay reachable from end users' browsers (Feishin calls
        /transfer directly, cross-origin) — give it the same reverse-proxy /
        firewall treatment as Navidrome's own port, not loopback-only."
fi

cat <<EOF
    ${GRN}Monochroma is set up.${RST}

    To run manually (skip this if the systemd services are installed):
      1) ${BOLD}./navidrome${RST}                                              # server on :$NAVIDROME_PORT
${transferer_run_line}
    Then open:  ${BOLD}http://localhost:$NAVIDROME_PORT${RST}   (Feishin UI; /app for the admin UI)

    Next steps / tips:
      - If you skipped the Tidal login, run ${BOLD}./navidrome tidal login${RST} before playback works
        (${BOLD}./navidrome tidal status${RST} checks it).
      - Put Navidrome behind a reverse proxy (nginx/Caddy) with TLS for remote use.
$transferer_tip
EOF

#!/usr/bin/env bash
# YiLink Community one-command deployment.
#
# Usage:
#   bash install.sh
#
# Two deployment modes:
#   1) Prebuilt binary (recommended): downloads from GitHub Releases, managed by
#      systemd — no Go / Docker required
#   2) Docker Compose: builds the image locally and runs it
#
# If GitHub is slow from your network, fill in a mirror proxy when asked
# (e.g. https://ghproxy.com/).
# Re-running the script upgrades in place; the database lives in a host
# directory and survives upgrades.
set -euo pipefail

REPO="Char0n111/YiLink"
VERSION="v1.0.0"
TARBALL="yilink-community-${VERSION}-linux-amd64.tar.gz"
INSTALL_DIR="/opt/yilink-server"

Cyan='\033[0;36m'; Green='\033[0;32m'; Yellow='\033[1;33m'; Red='\033[0;31m'; NC='\033[0m'
say()  { printf "%b\n" "${Cyan}==>${NC} $*"; }
ok()   { printf "%b\n" "${Green}[done]${NC} $*"; }
warn() { printf "%b\n" "${Yellow}[note]${NC} $*"; }
die()  { printf "%b\n" "${Red}[error]${NC} $*" >&2; exit 1; }

SUDO=""
if [ "$(id -u)" != 0 ]; then
  command -v sudo >/dev/null 2>&1 || die "root or sudo is required"
  SUDO="sudo"
fi

cd "$(dirname "$0")"

say "Checking environment"
command -v curl >/dev/null 2>&1 || die "curl is not installed"

printf "%b" "${Cyan}==>${NC} Choose deployment mode:"
echo
echo "  1) Prebuilt binary (recommended): downloads from GitHub Releases, systemd-managed"
echo "  2) Docker Compose: builds the image locally and runs it"
read -rp "Pick one [1]: " MODE
MODE=${MODE:-1}

# ── Common interactive prompts ──
say "Site parameters"
read -rp "Site URL (what clients use, e.g. https://clash.example.com): " SITE_URL
read -rp "Listen address [127.0.0.1:8080] (loopback behind a reverse proxy, or 0.0.0.0:port): " LISTEN
read -rp "Data directory (host path for the database) [/var/lib/yilink]: " DATA_DIR
read -rp "GitHub mirror proxy (e.g. https://ghproxy.com/ , Enter for direct): " GH_PROXY
LISTEN=${LISTEN:-127.0.0.1:8080}
DATA_DIR=${DATA_DIR:-/var/lib/yilink}
[ "$SITE_URL" != "${SITE_URL#http}" ] || SITE_URL="http://$SITE_URL"
mkdir -p "$DATA_DIR"

# ════════════════════════════════════════════
# Mode 1: prebuilt binary + systemd
# ════════════════════════════════════════════
if [ "$MODE" != "2" ]; then
  TMP=$(mktemp -d)
  trap 'rm -rf "$TMP"' EXIT

  DL_BASE="https://github.com/$REPO/releases/download/$VERSION"
  if [ -n "$GH_PROXY" ]; then
    DL_BASE="${GH_PROXY%/}/$DL_BASE"
    say "Downloading through mirror: ${GH_PROXY%/}"
  fi

  say "Downloading $TARBALL"
  curl -fL --connect-timeout 20 --retry 3 -o "$TMP/$TARBALL" "$DL_BASE/$TARBALL" \
    || die "Download failed. Check that the mirror is reachable and the release exists ($DL_BASE/$TARBALL)"

  say "Verifying SHA-256"
  curl -fL --connect-timeout 20 --retry 3 -o "$TMP/$TARBALL.sha256" "$DL_BASE/$TARBALL.sha256" \
    || warn "Checksum file could not be downloaded; skipping integrity verification"
  if [ -f "$TMP/$TARBALL.sha256" ]; then
    cd "$TMP" && sha256sum -c "$TARBALL.sha256" --quiet || die "SHA-256 mismatch; the file may have been tampered with"
    cd - >/dev/null
    ok "Integrity verified"
  fi

  say "Installing into $INSTALL_DIR"
  tar -xzf "$TMP/$TARBALL" -C "$TMP"
  $SUDO mkdir -p "$INSTALL_DIR"
  $SUDO cp "$TMP/yilink-server" "$INSTALL_DIR/yilink-server.new"
  $SUDO chmod 0755 "$INSTALL_DIR/yilink-server.new"
  if [ -f "$INSTALL_DIR/yilink-server" ]; then
    $SUDO cp -a "$INSTALL_DIR/yilink-server" "$INSTALL_DIR/yilink-server.bak-$(date +%Y%m%d%H%M%S)"
  fi
  $SUDO mv "$INSTALL_DIR/yilink-server.new" "$INSTALL_DIR/yilink-server"

  say "Creating runtime user and data directory"
  id yilink >/dev/null 2>&1 || $SUDO useradd -r -s /usr/sbin/nologin yilink
  $SUDO chown -R yilink:yilink "$DATA_DIR"

  say "Writing systemd unit"
  $SUDO tee /etc/systemd/system/yilink-server.service >/dev/null <<UNIT
[Unit]
Description=YiLink Community Server
After=network-online.target
Wants=network-online.target

[Service]
User=yilink
ExecStart=$INSTALL_DIR/yilink-server serve \\
  --listen $LISTEN \\
  --storage $DATA_DIR \\
  --base-url $SITE_URL \\
  --trust-proxy-headers
Restart=on-failure
RestartSec=3
NoNewPrivileges=true
ProtectSystem=strict
ReadWritePaths=$DATA_DIR

[Install]
WantedBy=multi-user.target
UNIT

  say "Starting service"
  $SUDO systemctl daemon-reload
  $SUDO systemctl enable --now yilink-server >/dev/null 2>&1

  say "Waiting for the service to come up"
  PORT=${LISTEN##*:}
  ready=0
  for _ in $(seq 1 30); do
    curl -sf "http://$LISTEN/healthz" >/dev/null 2>&1 && { ready=1; break; }
    sleep 2
  done
  [ "$ready" = 1 ] || die "Health check failed. Inspect logs with: $SUDO journalctl -u yilink-server -n 50"
else
# ════════════════════════════════════════════
# Mode 2: Docker Compose
# ════════════════════════════════════════════
  say "Checking environment"
  command -v docker >/dev/null 2>&1 || die "Docker is not installed — see https://docs.docker.com/engine/install/"
  docker compose version >/dev/null 2>&1 && COMPOSE="docker compose" || {
    command -v docker-compose >/dev/null 2>&1 || die "Docker Compose plugin is not installed"
    COMPOSE="docker-compose"
  }
  PORT=${LISTEN##*:}

  say "Writing docker-compose.yml and .env"
  cat > .env <<ENV
SITE_URL=$SITE_URL
PORT=$PORT
DATA_DIR=$DATA_DIR
ENV
  cat > docker-compose.yml <<YAML
services:
  yilink:
    build:
      context: ../server-core
      dockerfile: ../deploy/Dockerfile
    image: yilink-community:latest
    container_name: yilink
    restart: unless-stopped
    ports:
      - "$PORT:8080"
    environment:
      CNCP_ADDR: ":8080"
      CNCP_DB: "/data/cncp.db"
      CNCP_SITE_URL: "$SITE_URL"
    volumes:
      - "$DATA_DIR:/data"
YAML

  say "Building image and starting (first build may take a few minutes)"
  $SUDO $COMPOSE up -d --build
  ready=0
  for _ in $(seq 1 30); do
    curl -sf "http://127.0.0.1:$PORT/healthz" >/dev/null 2>&1 && { ready=1; break; }
    sleep 2
  done
  [ "$ready" = 1 ] || die "Health check failed. Inspect logs with: $SUDO $COMPOSE logs yilink"
fi

ok "YiLink Community deployed"
echo
echo "  Site URL     $SITE_URL"
echo "  Listen       $LISTEN"
echo "  Data dir     $DATA_DIR (include this in backups)"
echo
echo "  Next steps:"
echo "  1. Terminate HTTPS with nginx / caddy in front (clients require https)"
echo "  2. Configure site parameters per docs/PUBLIC_API.md (site name, announcement, plans)"
echo "  3. Integrate clients per the protocol — SDK example in sdk-dart/example"
echo
warn "Upgrading: git pull then re-run this script. Data is preserved; binary mode keeps a backup of the old build."

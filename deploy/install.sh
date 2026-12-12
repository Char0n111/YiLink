#!/usr/bin/env bash
# YiLink Community 一键部署。
#
# 用法：
#   bash install.sh
#
# 两种部署方式：
#   1) 预编译二进制（推荐）：从 GitHub Release 下载，systemd 托管，无需 Go / Docker
#   2) Docker Compose：本机构建镜像运行
#
# 国内网络可先填写 GitHub 加速代理（如 https://ghproxy.com/ ）。
# 升级时重新运行本脚本即可，数据库在宿主机数据目录里，不受影响。
set -euo pipefail

REPO="Char0n111/YiLink"
VERSION="v1.0.0"
TARBALL="yilink-community-${VERSION}-linux-amd64.tar.gz"
INSTALL_DIR="/opt/yilink-server"

Cyan='\033[0;36m'; Green='\033[0;32m'; Yellow='\033[1;33m'; Red='\033[0;31m'; NC='\033[0m'
say()  { printf "%b\n" "${Cyan}==>${NC} $*"; }
ok()   { printf "%b\n" "${Green}[完成]${NC} $*"; }
warn() { printf "%b\n" "${Yellow}[注意]${NC} $*"; }
die()  { printf "%b\n" "${Red}[错误]${NC} $*" >&2; exit 1; }

SUDO=""
if [ "$(id -u)" != 0 ]; then
  command -v sudo >/dev/null 2>&1 || die "需要 root 或 sudo 权限"
  SUDO="sudo"
fi

cd "$(dirname "$0")"

say "检查环境"
command -v curl >/dev/null 2>&1 || die "未安装 curl"

printf "%b" "${Cyan}==>${NC} 选择部署方式："
echo
echo "  1) 预编译二进制（推荐）：从 GitHub Release 下载，systemd 托管"
echo "  2) Docker Compose：本机构建镜像运行"
read -rp "请选择 [1]: " MODE
MODE=${MODE:-1}

# ── 公共交互：站点信息 ──
say "收集站点信息"
read -rp "站点地址（客户端访问的 URL，如 https://clash.example.com）: " SITE_URL
read -rp "服务监听地址 [127.0.0.1:8080]（配反代用回环，直连用 0.0.0.0:端口）: " LISTEN
read -rp "数据目录（放数据库，宿主机路径）[/var/lib/yilink]: " DATA_DIR
read -rp "GitHub 加速代理（如 https://ghproxy.com/ ，回车直连）: " GH_PROXY
LISTEN=${LISTEN:-127.0.0.1:8080}
DATA_DIR=${DATA_DIR:-/var/lib/yilink}
[ "$SITE_URL" != "${SITE_URL#http}" ] || SITE_URL="http://$SITE_URL"
mkdir -p "$DATA_DIR"

# ════════════════════════════════════════════
# 模式 1：预编译二进制 + systemd
# ════════════════════════════════════════════
if [ "$MODE" != "2" ]; then
  TMP=$(mktemp -d)
  trap 'rm -rf "$TMP"' EXIT

  DL_BASE="https://github.com/$REPO/releases/download/$VERSION"
  if [ -n "$GH_PROXY" ]; then
    DL_BASE="${GH_PROXY%/}/$DL_BASE"
    say "使用代理下载：${GH_PROXY%/}"
  fi

  say "下载 $TARBALL"
  curl -fL --connect-timeout 20 --retry 3 -o "$TMP/$TARBALL" "$DL_BASE/$TARBALL" \
    || die "下载失败。检查代理是否可达、Release 是否已发布（$DL_BASE/$TARBALL）"

  say "校验 SHA-256"
  curl -fL --connect-timeout 20 --retry 3 -o "$TMP/$TARBALL.sha256" "$DL_BASE/$TARBALL.sha256" \
    || warn "校验文件下载失败，跳过完整性校验"
  if [ -f "$TMP/$TARBALL.sha256" ]; then
    cd "$TMP" && sha256sum -c "$TARBALL.sha256" --quiet || die "SHA-256 校验不通过，文件可能被篡改"
    cd - >/dev/null
    ok "完整性校验通过"
  fi

  say "安装到 $INSTALL_DIR"
  tar -xzf "$TMP/$TARBALL" -C "$TMP"
  $SUDO mkdir -p "$INSTALL_DIR"
  $SUDO cp "$TMP/yilink-server" "$INSTALL_DIR/yilink-server.new"
  $SUDO chmod 0755 "$INSTALL_DIR/yilink-server.new"
  if [ -f "$INSTALL_DIR/yilink-server" ]; then
    $SUDO cp -a "$INSTALL_DIR/yilink-server" "$INSTALL_DIR/yilink-server.bak-$(date +%Y%m%d%H%M%S)"
  fi
  $SUDO mv "$INSTALL_DIR/yilink-server.new" "$INSTALL_DIR/yilink-server"

  say "创建运行用户与数据目录"
  id yilink >/dev/null 2>&1 || $SUDO useradd -r -s /usr/sbin/nologin yilink
  $SUDO chown -R yilink:yilink "$DATA_DIR"

  say "生成 systemd 服务"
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

  say "启动服务"
  $SUDO systemctl daemon-reload
  $SUDO systemctl enable --now yilink-server >/dev/null 2>&1

  say "等待服务就绪"
  PORT=${LISTEN##*:}
  ready=0
  for _ in $(seq 1 30); do
    curl -sf "http://$LISTEN/healthz" >/dev/null 2>&1 && { ready=1; break; }
    sleep 2
  done
  [ "$ready" = 1 ] || die "健康检查未通过。查看日志：$SUDO journalctl -u yilink-server -n 50"
else
# ════════════════════════════════════════════
# 模式 2：Docker Compose
# ════════════════════════════════════════════
  say "检查环境"
  command -v docker >/dev/null 2>&1 || die "未安装 Docker，安装见 https://docs.docker.com/engine/install/"
  docker compose version >/dev/null 2>&1 && COMPOSE="docker compose" || {
    command -v docker-compose >/dev/null 2>&1 || die "未安装 Docker Compose 插件"
    COMPOSE="docker-compose"
  }
  PORT=${LISTEN##*:}

  say "生成 docker-compose.yml 与 .env"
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

  say "构建镜像并启动（首次构建需要下载依赖，可能数分钟）"
  $SUDO $COMPOSE up -d --build
  ready=0
  for _ in $(seq 1 30); do
    curl -sf "http://127.0.0.1:$PORT/healthz" >/dev/null 2>&1 && { ready=1; break; }
    sleep 2
  done
  [ "$ready" = 1 ] || die "健康检查未通过。查看日志：$SUDO $COMPOSE logs yilink"
fi

ok "YiLink Community 已部署"
echo
echo "  站点地址     $SITE_URL"
echo "  监听         $LISTEN"
echo "  数据目录     $DATA_DIR（请纳入备份）"
echo
echo "  下一步："
echo "  1. 未配 HTTPS 的用 nginx / caddy 反代（客户端要求 https）"
echo "  2. 按 docs/PUBLIC_API.md 配置站点参数（站点名、公告、套餐）"
echo "  3. 客户端按协议接入，SDK 示例见 sdk-dart/example"
echo
warn "升级：git pull 后重新运行本脚本，数据不会丢失。二进制模式会自动备份旧版。"

#!/usr/bin/env bash
# YiLink Community 一键部署（Docker Compose）。
#
# 用法：
#   bash install.sh
#
# 交互收集站点地址、监听端口、数据目录，然后构建镜像、启动容器、健康检查。
# 升级时重新运行本脚本即可（数据库在宿主机数据目录里，不受重建影响）。
set -euo pipefail

Cyan='\033[0;36m'; Green='\033[0;32m'; Yellow='\033[1;33m'; Red='\033[0;31m'; NC='\033[0m'
say()  { printf "%b\n" "${Cyan}==>${NC} $*"; }
ok()   { printf "%b\n" "${Green}[完成]${NC} $*"; }
warn() { printf "%b\n" "${Yellow}[注意]${NC} $*"; }
die()  { printf "%b\n" "${Red}[错误]${NC} $*" >&2; exit 1; }

cd "$(dirname "$0")"

say "检查环境"
command -v docker >/dev/null 2>&1 || die "未安装 Docker，安装见 https://docs.docker.com/engine/install/"
docker compose version >/dev/null 2>&1 && COMPOSE="docker compose" || {
  command -v docker-compose >/dev/null 2>&1 || die "未安装 Docker Compose 插件"
  COMPOSE="docker-compose"
}
command -v curl >/dev/null 2>&1 || die "未安装 curl"
if ! docker info >/dev/null 2>&1; then
  warn "当前用户无权访问 Docker 守护进程，尝试用 sudo 继续"
  SUDO="sudo"
  $SUDO docker info >/dev/null 2>&1 || die "sudo 后仍无法访问 Docker"
else
  SUDO=""
fi

say "收集站点信息"
read -rp "站点地址（客户端访问的 URL，如 https://clash.example.com）: " SITE_URL
read -rp "宿主机监听端口 [8080]: " PORT
read -rp "数据目录（放数据库，宿主机路径）[/var/lib/yilink]: " DATA_DIR
SITE_URL=${SITE_URL:-http://$(hostname -I 2>/dev/null | awk '{print $1}'):8080}
PORT=${PORT:-8080}
DATA_DIR=${DATA_DIR:-/var/lib/yilink}
[ "$SITE_URL" != "${SITE_URL#http}" ] || SITE_URL="http://$SITE_URL"
mkdir -p "$DATA_DIR"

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
ok "配置已写入 deploy/.env 与 deploy/docker-compose.yml"

say "构建镜像并启动（首次构建需要下载依赖，可能数分钟）"
$SUDO $COMPOSE up -d --build

say "等待服务就绪"
ready=0
for _ in $(seq 1 30); do
  if curl -sf "http://127.0.0.1:$PORT/healthz" >/dev/null 2>&1; then ready=1; break; fi
  sleep 2
done
[ "$ready" = 1 ] || die "健康检查未通过。查看日志：$SUDO $COMPOSE logs yilink"

ok "YiLink Community 已部署"
echo
echo "  站点地址     $SITE_URL"
echo "  健康检查     http://127.0.0.1:$PORT/healthz"
echo "  站点信息     http://127.0.0.1:$PORT/api/v1/meta"
echo "  数据目录     $DATA_DIR（请纳入备份）"
echo
echo "  下一步："
echo "  1. 用 nginx / caddy 反代 HTTPS 到 127.0.0.1:$PORT（客户端要求 https）"
echo "  2. 按 docs/PUBLIC_API.md 配置站点参数（站点名、公告、套餐）"
echo "  3. 客户端按协议接入，SDK 示例见 sdk-dart/example"
echo
warn "升级：git pull 后重新运行本脚本即可，数据不会丢失。"

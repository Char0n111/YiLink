# YiLink Community

> **cncp/v1 客户端接入协议**的社区版：轻量的订阅分发服务端协议层 + 最小 Dart SDK。

**License** AGPL-3.0 · **Protocol** cncp/v1 · **Go** 1.26+

---

## 免责声明

YiLink是一个由YiLink团队维护的项目，遵循 AGPL-3.0 许可证，致力于保持完整的代码开放性和修改透明性。

任何个人或企业使用本项目所导致的后果由使用者自行承担，与本项目开发者无关。请遵守所在地区的法律法规。

## 这是什么

这是一个基于 Clash Meta（mihomo）内核的**加密订阅分发系统（服务端）**：目标是**在不暴露订阅链接与配置文件的前提下**分发节点——客户端拿到的永远是按设备加密的信封，明文配置不出服务端、不落客户端磁盘

本项目**只留有基础协议**。上游渠道管理、支付对接、管理后台、官网这些「运营能力」属于商业版（Pro），不在本仓库

## 特性

- **客户端协议 `/api/v1` 全量实现**（16 端点）：设备注册、邮箱注册与登录（含验证码）、会话管理、套餐与统计查询、配置分发、连接密码校验、心跳、错误上报、诊断日志
- **配置加密下发**：服务端为每台设备生成密钥对信封（X25519 + HKDF-SHA256 + AES-256-GCM），配置明文只在客户端内存中出现
- **连接密码闸门**（可选）：分享时临时加的第二道口令；验证成功后客户端记住版本指纹，不改密码就不再重复验证
- **会话与防滥用骨架**：64 位会话令牌（服务端只存哈希）、nonce 防重放、按端点的限速事件表、在线排队
- **公开订阅** `/s/{slug}`：兼容 Clash / sing-box 客户端直接拉取（slug 即凭据，保密分发）
- **一键部署脚本**：预编译二进制（systemd 托管，无需 Go / Docker）或 Docker Compose 两种模式，支持填写 GitHub 加速代理

## 快速开始

### 服务端（一键脚本）

```bash
git clone https://github.com/Char0n111/YiLink.git
cd YiLink/deploy
bash install.sh
```

交互选择部署方式与站点参数：

- **模式 1（推荐）预编译二进制**：从 GitHub Release 下载（可填加速代理，如 `https://ghproxy.com/`），systemd 托管，无需 Go 与 Docker
- **模式 2 Docker Compose**：本机构建镜像运行

脚本自动完成下载/构建、systemd 服务注册、健康检查；数据在宿主机数据目录，升级重跑不丢数据。启动后检查：

```bash
curl http://127.0.0.1:8080/healthz        # ok
curl http://127.0.0.1:8080/api/v1/meta    # 站点信息
```

### 编译

```bash
go build -o yilink-server ./cmd/cncp-server
./yilink-server serve \
  --listen 127.0.0.1:8080 \
  --storage /var/lib/yilink \
  --base-url https://your-site.example \
  --trust-proxy-headers
```

站点参数（站点名、公告、联系方式、背景图、套餐）通过 `settings` 表配置，详见 [docs/PUBLIC_API.md](docs/PUBLIC_API.md)。

### 通过 SDK 接入

```dart
import 'package:cncp_sdk/cncp_sdk.dart';

final api = CncpApi(baseUrl: 'https://your-site.example');

// 生成设备密钥对并注册
final (publicKey, privateKey) = await CncpCrypto.generateDeviceKey();
final deviceId = 'd_${CncpCrypto.randomHex(16)}';
await api.registerDevice(deviceId: deviceId, publicKey: publicKey, name: 'my-client');

// 登录
final login = await api.login(
  email: 'you@example.com',
  password: 'your-password',
  deviceId: deviceId,
);
api.token = login.token;

// 获取配置文件：SDK 内部用设备私钥解密信封，直接得到内核可用的明文
final config = await api.fetchConfig(
  deviceId: deviceId,
  planId: 'your-plan-id',
  privateKey: privateKey,
);
print(config.content);
```

完整示例见 [sdk-dart/example](sdk-dart/example)。

## 协议文档

详见 **[docs/PUBLIC_API.md](docs/PUBLIC_API.md)**

## Community vs Pro

| 能力 | Community（本仓库） | Pro（商业版） |
| --- | --- | --- |
| 客户端协议 `/api/v1` | ✅ | ✅ |
| 加密配置分发 | ✅ | ✅ |
| 公开订阅 `/s/{slug}` | ✅ | ✅ |
| 连接密码闸门 | ✅ | ✅ |
| 上游渠道管理 / 多上游故障转移 | ❌ | ✅ |
| 支付 / 订单 / 发卡网对接 | ❌ | ✅ |
| 管理后台 + 官网前端 | ❌ | ✅ |
| 节点筛选与改写规则 | ❌ | ✅ |
| 官方客户端（Windows / Android） | ❌ | ✅ |

Pro 不在本仓库。你可以永远免费使用 Community 运行自己的项目。

## 兼容的客户端

任何实现 cncp/v1 的客户端。官方客户端（依链 / YiLink）不在本仓库开源。


## 目录结构

```
docs/PUBLIC_API.md    协议文档（先读这个）
server-core/          Go 服务端：协议层 + 通用件
sdk-dart/             最小 Dart SDK + 接入示例
deploy/               一键部署脚本 + Dockerfile + docker-compose
```

## 许可证

- 代码：[AGPL-3.0](LICENSE)——用本仓库对外提供网络服务时，衍生服务端需同样开源
- 文档：CC BY 4.0
- 商标：依链 / YiLink 名称与标识不属于本仓库授权范围，请勿用于仿冒客户端或站点


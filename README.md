# YiLink Community

> **cncp/v1 客户端接入协议**的社区版：轻量的订阅分发服务端协议层 + 最小 Dart SDK。
> 自建你的订阅分发站点，或让任何客户端接入任何兼容本协议的站点。

**License** AGPL-3.0 · **Protocol** cncp/v1 · **Go** 1.26+

---

## 这是什么

自建订阅分发站点，服务端至少要做五件事：**设备注册、账号认证、配置加密分发、连接前的口令闸门、用量上报**。这个仓库给出这五件事的完整协议层实现，外加一个可以直接对接的最小客户端 SDK。

它**只有协议**。上游渠道管理、支付对接、管理后台、官网这些「运营能力」属于商业版（Pro），不在本仓库——所以自建者用它跑起来一个站点，不会 accidentally 变成你的竞争对手。

## 特性

- **客户端协议 `/api/v1` 全量实现**（16 端点）：设备注册、邮箱注册与登录（含验证码）、会话管理、套餐与统计查询、配置分发、连接密码校验、心跳、错误上报、诊断日志
- **配置加密下发**：服务端为每台设备生成密钥对信封（X25519 + HKDF-SHA256 + AES-256-GCM），配置明文只在客户端内存中出现
- **连接密码闸门**（可选）：站长分享时临时加的第二道口令；验证成功后客户端记住版本指纹，站长不改密码就不再重复验证
- **会话与防滥用骨架**：64 位会话令牌（服务端只存哈希）、nonce 防重放、按端点的限速事件表、在线排队
- **公开订阅** `/s/{slug}`：兼容 Clash / sing-box 客户端直接拉取（slug 即凭据，保密分发）
- **客户端诊断**：错误上报与日志上传，服务端**二次脱敏**（防上游地址经日志泄露）
- **最小 Dart SDK**：登录 → 取配置 → 解密，几十行接入
- **Docker 一键部署**

## 快速开始

### 服务端（Docker Compose）

```bash
git clone https://github.com/Char0n111/YiLink.git
cd YiLink/deploy
SITE_URL=https://your-site.example docker compose up -d
```

启动后检查：

```bash
curl http://localhost:8080/healthz        # ok
curl http://localhost:8080/api/v1/meta    # 站点信息
```

### 服务端（源码编译）

```bash
go build -o cncp-server ./cmd/cncp-server
./cncp-server serve \
  --listen 127.0.0.1:8080 \
  --storage /var/lib/yilink \
  --base-url https://your-site.example \
  --trust-proxy-headers
```

站点参数（站点名、公告、联系方式、背景图、套餐）通过 `settings` 表配置，详见 [docs/PUBLIC_API.md](docs/PUBLIC_API.md)。

### 客户端接入（Dart SDK）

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

// 取配置：SDK 内部用设备私钥解密信封，直接得到内核可用的明文
final config = await api.fetchConfig(
  deviceId: deviceId,
  planId: 'your-plan-id',
  privateKey: privateKey,
);
print(config.content);
```

完整示例见 [sdk-dart/example](sdk-dart/example)。

## 协议文档

**[docs/PUBLIC_API.md](docs/PUBLIC_API.md)** —— 全部端点的请求/响应形状、错误码全表、鉴权与防重放规则、限流语义。按文档实现即可接入，无需看服务端源码。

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

Pro 不在本仓库。自建者可以永远免费使用 Community 跑自己的站点。

## 兼容的客户端

任何实现 cncp/v1 的客户端。官方客户端（依链 / YiLink）不在本仓库开源。

## 目录结构

```
docs/PUBLIC_API.md    协议文档（先读这个）
server-core/          Go 服务端：协议层 + 通用件
sdk-dart/             最小 Dart SDK + 接入示例
deploy/               Dockerfile + docker-compose
```

## 许可证

- 代码：[AGPL-3.0](LICENSE)——用本仓库对外提供网络服务时，衍生服务端需同样开源
- 文档：CC BY 4.0

**商标说明**：依链 / YiLink 名称与标识不属于本仓库的授权范围，请勿用于仿冒客户端或站点。

# YiLink Community

> The community edition of the **cncp/v1** client access protocol: a lightweight subscription-distribution server protocol layer + a minimal Dart SDK.
> Run your own subscription-distribution site, or let any client talk to any site that speaks this protocol.

**License** AGPL-3.0 · **Protocol** cncp/v1 · **Go** 1.26+

---

## What is this

Running a subscription-distribution site requires at least five server-side pieces: **device registration, account authentication, encrypted config distribution, a connect-password gate, and usage reporting**. This repository ships the complete protocol-layer implementation of all five, plus a minimal client SDK you can integrate directly.

It ships **only the protocol**. Upstream channel management, payment integration, the admin dashboard and the public website are "operational" capabilities that belong to the commercial edition (Pro) and are intentionally not in this repository — so someone self-hosting Community never accidentally becomes your competitor.

## Features

- **Full client protocol `/api/v1`** (16 endpoints): device registration, e-mail sign-up & sign-in (with verification codes), session management, plan & stats queries, config distribution, connect-password verification, heartbeat, error reporting, diagnostic logs
- **Encrypted config delivery**: the server wraps every config in a per-device keypair envelope (X25519 + HKDF-SHA256 + AES-256-GCM); plaintext never leaves client memory
- **Connect-password gate** (optional): a second, temporary passphrase for sharing; clients remember the version fingerprint after one successful verification and are not asked again until the passphrase changes
- **Session & abuse skeleton**: 64-char session tokens (server stores hashes only), nonce replay protection, a rate-event table per endpoint, online-admission queue
- **Public subscription** `/s/{slug}`: pull directly with Clash / sing-box clients (the slug *is* the credential — distribute it privately)
- **Client diagnostics**: error reports and log uploads, sanitized a second time server-side (so upstream URLs can never leak through logs)
- **Minimal Dart SDK**: sign in → fetch config → decrypt, in a few dozen lines
- **One-command deployment**

## Quick start

### Server (one-command script)

```bash
git clone https://github.com/Char0n111/YiLink.git
cd YiLink/deploy
bash install.sh
```

You'll be asked to pick a deployment mode and fill in the site parameters:

- **Mode 1 (recommended) prebuilt binary**: downloads from GitHub Releases (fill in a mirror proxy if needed, e.g. `https://ghproxy.com/`), managed by systemd — no Go or Docker required
- **Mode 2 Docker Compose**: builds the image locally and runs it

The script handles download/build, systemd registration (or compose), and a health check. Data lives in a host directory, so re-running the script upgrades without data loss. After startup:

```bash
curl http://127.0.0.1:8080/healthz        # ok
curl http://127.0.0.1:8080/api/v1/meta    # site info
```

### Server (build from source)

```bash
go build -o yilink-server ./cmd/cncp-server
./yilink-server serve \
  --listen 127.0.0.1:8080 \
  --storage /var/lib/yilink \
  --base-url https://your-site.example \
  --trust-proxy-headers
```

Site parameters (site name, announcement, contact, background image, plans) live in the `settings` table — see [docs/PUBLIC_API.md](docs/PUBLIC_API.md).

### Client integration (Dart SDK)

```dart
import 'package:cncp_sdk/cncp_sdk.dart';

final api = CncpApi(baseUrl: 'https://your-site.example');

// Generate a device keypair and register the device
final (publicKey, privateKey) = await CncpCrypto.generateDeviceKey();
final deviceId = 'd_${CncpCrypto.randomHex(16)}';
await api.registerDevice(deviceId: deviceId, publicKey: publicKey, name: 'my-client');

// Sign in
final login = await api.login(
  email: 'you@example.com',
  password: 'your-password',
  deviceId: deviceId,
);
api.token = login.token;

// Fetch config: the SDK decrypts the per-device envelope internally and
// returns kernel-ready plaintext
final config = await api.fetchConfig(
  deviceId: deviceId,
  planId: 'your-plan-id',
  privateKey: privateKey,
);
print(config.content);
```

Full example in [sdk-dart/example](sdk-dart/example).

## Protocol documentation

**[docs/PUBLIC_API.md](docs/PUBLIC_API.md)** — every endpoint's request/response shape, the full error-code table, auth & anti-replay rules, rate-limit semantics. Implement against the document alone; reading the server source is unnecessary.

## Community vs Pro

| Capability | Community (this repo) | Pro (commercial) |
| --- | --- | --- |
| Client protocol `/api/v1` | ✅ | ✅ |
| Encrypted config delivery | ✅ | ✅ |
| Public subscription `/s/{slug}` | ✅ | ✅ |
| Connect-password gate | ✅ | ✅ |
| Upstream management / multi-upstream failover | ❌ | ✅ |
| Payment / orders / card-shop integration | ❌ | ✅ |
| Admin dashboard + website frontend | ❌ | ✅ |
| Node filtering & rewrite rules | ❌ | ✅ |
| Official clients (Windows / Android) | ❌ | ✅ |

Pro is not in this repository. Self-hosters can run Community for their own sites, free forever.

## Compatible clients

Any client implementing cncp/v1. The official YiLink client is not open-sourced in this repository.

## Repository layout

```
docs/PUBLIC_API.md    protocol documentation (read this first)
server-core/          Go server: protocol layer + shared components
sdk-dart/             minimal Dart SDK + integration example
deploy/               one-command installer + Dockerfile + docker-compose
```

## License

- Code: [AGPL-3.0](LICENSE) — if you serve this project over a network, derived server code must be open-sourced as well
- Documentation: CC BY 4.0

**Trademark**: the names 依链 / YiLink and their marks are not licensed by this repository. Do not use them for impostor clients or sites.

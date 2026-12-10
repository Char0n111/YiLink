# 依链客户端接入协议（cncp/v1）

本文档描述**客户端接入协议**：任何第三方客户端只要按此实现，就能接入任何兼容本协议的服务端。

**范围**：通用约定 + 客户端协议 `/api/v1` + 静态资源。不包含订阅链接、支付、管理端与后台接口——它们不属于接入协议。

**站点地址**：下文所有 `https://your-site.example` 换成你要接入的站点地址即可。

---

## 通用约定

### 1.1 统一响应封套

成功：`{"ok":true,"data":...}`。失败：`{"ok":false,"error":{"code":"...","message":"..."}}`。

| 字段 | 类型 | 说明 |
| --- | --- | --- |
| `ok` | bool | 成功 `true`，失败 `false` |
| `data` | any | 仅成功时出现（`omitempty`） |
| `error` | object | 仅失败时出现（`omitempty`）；含 `code`、`message`，`Extra` 的键**平铺**进 `error` 对象（与 PHP 数组加号合并一致），`code`/`message` 不允许被覆盖 |

顺序：`ok` → `data` → `error`；`error` 内先 `code` 再 `message`（`errorEnvelope.MarshalJSON` 用 map 合并，键序由 `encoding/json` 的键排序决定，实际输出为 `code`、`message` 在最前，其余附加字段随后）。

写响应的头（`writeJSON`）全部响应都带：

```
Content-Type: application/json; charset=utf-8
Cache-Control: no-store
X-Content-Type-Options: nosniff
Referrer-Policy: no-referrer
```

编码器为 `json.NewEncoder` 且 **`encoder.SetEscapeHTML(false)`**：中文、`/` 都不转义；`Encode` 会在末尾追加一个换行。

失败时若错误码为 `unauthorized`，额外发送头：`WWW-Authenticate: Bearer realm="Clash Client API"`。

方法不允许时（`WriteMethodNotAllowed`）：HTTP 405 + `Allow: <允许方法，", " 连接>` + `{"ok":false,"error":{"code":"method_not_allowed","message":"请求方法不允许。"}}`。注意 `method_not_allowed` **不在** `errorTable` 里，状态码由该函数直接写 405。

### 1.2 错误码全表

| code | HTTP | 中文文案 |
| --- | --- | --- |
| `invalid_request` | 400 | 请求参数不正确。 |
| `unauthorized` | 401 | 登录状态无效或已过期。 |
| `forbidden` | 403 | 没有权限执行该操作。 |
| `device_not_active` | 403 | 该设备尚未激活，请重新登录后再试。 |
| `device_limit_reached` | 403 | 设备数量已达上限，请移除不用的设备后重试。 |
| `queue_full` | 503 | 站点当前在线人数已满，请稍后重试。 |
| `account_pending` | 403 | 账号正在等待审核，通过后重新登录即可。 |
| `account_disabled` | 403 | 该账号已被停用。 |
| `account_banned` | 403 | 账号已被临时封禁，请稍后再试或联系客服。 |
| `account_expired` | 403 | 套餐已到期，续费后即可继续使用。 |
| `quota_exceeded` | 403 | 流量额度已用完，续费后即可继续使用。 |
| `no_plan` | 403 | 还没有可用的套餐，请先购买套餐。 |
| `qq_required` | 403 | 请先在个人资料里绑定 QQ 号。 |
| `not_found` | 404 | 资源不存在。 |
| `rate_limited` | 429 | 操作过于频繁，请稍后再试。 |
| `registration_disabled` | 403 | 本站暂未开放注册。 |
| `upstream_error` | 502 | 订阅源暂时不可用。 |
| `internal_error` | 500 | 服务器内部错误。 |
| `connect_password_invalid` | 403 | 连接密码不正确，请重新输入。 |
| `api_quota_exceeded` | 429 | API 调用次数已用完，请等下一个周期自动恢复，或提高额度后重试。 |
| `api_plan_required` | 403 | 当前套餐不支持 API 调用，请购买或开通支持 API 的套餐后再试。 |
| `api_disabled` | 403 | 本站已关闭开发者 API。 |

未知错误码：状态 500、文案取 `internal_error`。`internal_error` 且带 `Cause` 时服务端写日志，`cause` 不外发；非协议错误统一包成 `internal_error`。

`queue_full` 的 `error` 对象额外平铺：

| 字段 | 类型 | 说明 |
| --- | --- | --- |
| `queuePosition` | int | 排队位次 |
| `queueSize` | int | 在等设备数 |
| `online` | int | 当前在线数 |
| `limit` | int | `max_online_connections` |
| `retryAfterSeconds` | int | 恒 `30` |

文案为 `fmt.Sprintf("当前在线已满（%d/%d），你排在第 %d 位（共 %d 台设备在等），请稍后重试。", online, limit, position, waiting)`。

### 1.3 鉴权

- **会话令牌**：明文 token 为 **64 位小写十六进制**，由服务端随机生成。
- 传输：`Authorization: Bearer <token>`，前缀比较用 `EqualFold("bearer ")`，要求头部长度 > 7；`authenticate` **只**认这个头。
- TTL：`SessionTTL = 30 * 24 * time.Hour`；`expiresAt` 是 Unix 秒。过期会话在 `Authenticate` 里被撤销并回 `unauthorized`。
- 设备 id 形态：`ValidDeviceID` = 前缀 `d_` + 32 位小写 hex，**总长 34**。
- 需要 Bearer 的端点：`/api/v1/auth/logout`、`/api/v1/account`、`/api/v1/connection/heartbeat`、`/api/v1/config`、`/api/v1/connect-password/verify`、`/api/v1/report`、`/api/v1/log`。

### 1.4 限流与防重放

| 项 | 规则 | 超限表现 |
| --- | --- | --- |
| 登录失败 | 按 IP + 账号维度限流 | 429 `rate_limited` |
| 发码（每 IP / 同邮箱重发 / 同邮箱每日） | 各自独立限流 | 静默成功（响应体与状态码不变） |
| 验证码校验 | 有错误次数上限 | 429 `rate_limited` |
| 错误上报 | 每账号按小时限条 | 仍 202，`dropped: true` |
| 自助注册 | 每 IP 按小时限次 | 429 `rate_limited` |
| 连接密码 | 按设备维度限流 | 429 `rate_limited` |
| 在线排队 | 站点可配置最大在线数 | 503 `queue_full` |

具体阈值由站点自行配置，协议不承诺数值。客户端应把 429 当作「稍后重试」信号，不要依赖具体次数或窗口。


防重放（仅 `/api/v1/config`）：`ts` 与服务器时间差 > `TimestampSkew = 300s` 拒绝；`nonce` 16..64 字符、仅 `0-9a-fA-F`、一次性，保留窗口 `NonceWindow = 10 * time.Minute`。

### 1.5 请求体大小上限

| 端点 | 上限 | 常量 |
| --- | --- | --- |
| 所有 `readJSON` 端点 | 16 KiB | `maxRequestBody = 16 * 1024` |
| `POST /api/v1/report` | 96 KiB |
| `POST /api/v1/log` | 768 KiB | `maxClientLogBody = 768 * 1024` |
| `POST /api/v1/connection/heartbeat` | 4096 字节 | `io.LimitReader(request.Body, 4096)` |
| `/bg` | 无请求体 | — |

超限/读失败的文案（均 `invalid_request`）：`"请求内容过大。"`（`ContentLength > limit` 或读到 `limit+1` 字节）、`"无法读取请求内容。"`、`"请求体必须是 JSON。"`（去空白后为空）、`"JSON 格式不正确。"`（`json.Unmarshal` 失败到 `map[string]any`）。

### 1.6 请求头约定

- `Content-Type`：服务端**不校验**，只要 body 是合法 JSON 即可（代码未校验 Content-Type）。
- `User-Agent`：不影响鉴权，但决定两件事 ——（a）`/api/v1`（meta）按 UA 选平台更新说明与安卓完整性哈希；（b）设备注册时 `appVersion` 缺失则从 UA 兜底。
- 安卓：`ClashClient-Android/<版本>`；Windows：`ClashClient/<版本>`；`parseClientVersion` 只认安卓，`clientVersionFromUA` 两个都认。
- 无 `X-Device-Id`、无请求签名、无 nonce 头：设备身份来自 body 的 `deviceId` 与 `Authorization` 里的会话。

## 客户端协议 /api/v1

### GET /api/v1
### GET /api/v1/meta

两者注册到同一个处理器，响应**完全等价**。

- 鉴权：无。
- 请求体：无。请求头：`User-Agent` 影响 `releaseNotes`/`releaseNotesHtml` 与 `integrity.androidSha256`/`androidVersion` 的选取（安卓 UA 取 `android_*` 设置，Windows 取默认，认不出则平台为空串）。
- 成功：`200`，`data` = Meta 对象。
- 失败：非 GET → `405` `method_not_allowed`（`Allow: GET`）。

| 字段 | 类型 | 必填 | 说明 |
| --- | --- | --- | --- |
| `protocol` | string | 恒有 | `"cncp/v1"` |
| `siteName` | string | 恒有 | 设置 `site_name`，默认 `"Clash 节点分发"` |
| `minClient` | string | 恒有 | 旧字段，语义为 Windows |
| `features` | object | 恒有 | 见下表 |
| `contact` | object | 恒有 | `qq`,`qqGroup`,`purchaseHint`,`purchaseUrl`,`feedbackGroup` |
| `securityNotice` | string | 恒有 | 公告纯文本（`markdown.PlainText`，空则 `DefaultSecurityNotice`） |
| `registerUrl` | string | 恒有 | `{baseURL}/register` |
| `announcement` | string | 恒有 | 公告 Markdown 原文 |
| `announcementHtml` | string | 恒有 | 公告渲染后的 HTML |
| `clientTitle` | string | 恒有 | 设置 `client_title` → `siteName` → `DefaultClientTitle` |
| `latestVersion` | string | 恒有 | 旧字段（Windows） |
| `forceUpdate` | bool | 恒有 | 强制更新 |
| `androidMinClient` | string | 恒有 | 空 = 跟 Windows 一样 |
| `androidLatestVersion` | string | 恒有 | 同上 |
| `androidForceUpdate` | bool | 恒有 | 同上 |
| `downloadUrl` | string | 恒有 | 旧字段，语义为 Windows 下载地址 |
| `windowsDownloadUrl` | string | 恒有 | Windows 安装包 |
| `androidDownloadUrl` | string | 恒有 | 安卓 APK |
| `releaseNotes` | string | 恒有 | 更新说明 Markdown（按平台） |
| `releaseNotesHtml` | string | 恒有 | 更新说明 HTML |
| `delayTestUrl` | string | 恒有 | 默认 `"HTTP://www.gstatic.com/generate_204"` |
| `delayTestTimeoutMs` | int | 恒有 | 默认 `8000` |
| `popup` | object | 恒有 | `active`(bool),`id`,`title`,`markdown`,`html`,`closeDelaySeconds`(int),`showMode` |
| `emailCode` | object | 恒有 | `enabled`(bool),`resendSeconds`(int),`codeLength`(int),`resetUrl`,`loginUrl` |
| `background` | object | 恒有 | `url`,`dim`(float64),`version`,`items`(omitempty)：`[]{url,version}`，仅 >1 张时下发 |
| `speedRank` | object | 恒有 | `available`(bool),`slot`,`testedAt`(int64),`nodes`([]string),`ceilingMbps`(int,omitempty),`nodesMbps`(map[string]int,omitempty) |
| `connectPassword` | object | 恒有 | `enabled`(bool),`hint`；**不含密码** |
| `integrity` | object | 恒有 | `androidSha256`(omitempty),`androidVersion`(omitempty) |
| `qqNumber` | string | 恒有 | 与 `contact.qq` 同值（扁平兼容） |
| `qqGroup` | string | 恒有 | 与 `contact.qqGroup` 同值 |
| `purchaseHint` | string | 恒有 | 与 `contact.purchaseHint` 同值 |
| `purchaseUrl` | string | 恒有 | 设置 `purchase_url`，空 = 未配 |
| `serverTime` | int64 | 恒有 | Unix 秒 |
| `installed` | bool | 恒有 | `true` |
| `brand` | string | 恒有 | = `siteName` |
| `feedbackGroup` | string | 恒有 | 设置 `feedback_group` → `contact_qq_group` → 空 |
| `texts` | map[string]string | 可选 | `omitempty`，设置 `client_texts` 的 JSON |

`features` 字段（顺序即结构体顺序）：`deviceRegistration`(true)、`requiresDeviceActivation`(true)、`selfRegistration`(= 设置 `allow_registration`，默认 true)、`requiresQq`(true)、`requiresPlanGrant`(true)、`configEncryption`(**string**，值为 `"x25519-hkdf-sha256-aes256gcm"`)、`autoActivateAccount`(设置 `auto_activate_account`，默认 true)、`nodeSelection`(true)、`modeSelection`(true)、`errorReport`(true)、`deviceSelfService`(true)、`configFormats`(`[]string{"clash","singbox"}`)。

`background.version` = `sha256(url)` 前 8 字节 hex；`dim` 默认 `0.35`，夹取 `0..0.85`；多图时每项 `url` 为 `{root}/bg?i={index}`（`root` = 去掉末尾 `/` 的 baseURL，末段为 `bg`）。

### GET /api/v1/plans

- 鉴权：无。
- 请求体：无。
- 成功：`200`，`data` = `{"plans":[...]}`；空目录明确返回 `{"plans":[]}`（不是 404）。
- 失败：非 GET → 405；查询失败 → `internal_error`。

| 字段 | 类型 | 必填 | 说明 |
| --- | --- | --- | --- |
| `plans` | array | 恒有 | 元素见下表（只含 `listed=1` 的套餐） |
| `plans[].id` | int64 | 恒有 | 套餐 id |
| `plans[].name` | string | 恒有 | 套餐名 |
| `plans[].title` | string | 恒有 | 展示标题 |
| `plans[].durationDays` | int | 恒有 | 时长（天） |
| `plans[].deviceLimit` | int | 恒有 | 设备数上限 |
| `plans[].trafficLimitBytes` | int64 | 恒有 | 流量额度（字节） |
| `plans[].priceCents` | int64 | 恒有 | 价格（分） |
| `plans[].sortOrder` | int | 恒有 | 排序 |

### GET /api/v1/stats

- 鉴权：无。请求体：无。
- 成功：`200`，`data` = `{"onlineUsers":int,"todayConnections":int,"totalConnections":int}`（`onlineUsers` = 最近 5 分钟有心跳的设备数；跨天后当日计数按 0 显示）。
- 失败：非 GET → 405。

### POST /api/v1/devices/register

- 鉴权：无。
- 请求体上限 16 KiB。
- 成功：`201`。

| 字段 | 类型 | 必填 | 说明 |
| --- | --- | --- | --- |
| `deviceId` | string | 是 | 必须是 `d_` + 32 位小写 hex |
| `keyId` | string | 否 | 密钥标识，原样存 |
| `publicKey` | string | 是 | 设备 X25519 公钥，严格 base64 且**必须 32 字节** |
| `name` | string | 否 | 设备名；去控制字符（`<0x20`、`0x7F`），超 80 rune 截断 |
| `platform` | string | 否 | 收敛为 `windows`/`android`/`macos`/`linux`/`ios`，其它 → `unknown` |
| `appVersion` | string | 否 | 缺失则从 `User-Agent` 的 `ClashClient-Android/`、`ClashClient/` 兜底 |

响应 `data`：

| 字段 | 类型 | 说明 |
| --- | --- | --- |
| `deviceId` | string | 原样回显 |
| `status` | string | 新设备 `pending`；公钥变更重置为 `pending` |
| `created` | bool | 是否新建（既有客户端据此区分"新设备待激活"） |
| `serverTime` | int64 | Unix 秒 |

失败：`invalid_request` + `"deviceId 格式不正确。"`、`invalid_request` + `"设备公钥格式不正确。"`、体超限三连文案、`internal_error`。非 POST → 405。

幂等：同 `deviceId` 重复注册只刷新 `name`/`platform`/`lastSeen`，不动 `publicKey`；公钥变了才回到 `pending`。

### GET /api/v1/devices/{deviceId}

- 鉴权：无。路径参数 `deviceId`。
- 请求体：无。
- 成功：`200`。
- 失败：`deviceId` 非法 → `400` `invalid_request` + `"deviceId 格式不正确。"`；非 GET → 405 + `Allow: GET`（兜底处理器用正则 `^/api/v1/devices/d_[a-f0-9]{32}$` 判 405）。

| 字段 | 类型 | 说明 |
| --- | --- | --- |
| `deviceId` | string | 回显 |
| `found` | bool | 设备是否存在 |
| `status` | string | 存在时为设备状态；不存在为 `"unknown"` |
| `created` | bool | 不存在时 `false` |
| `hasAccount` | bool | `device.AccountID != ""` |
| `serverTime` | int64 | Unix 秒 |

设备不存在仍返回 200（`found:false`），不报 404。

### POST /api/v1/auth/register

- 鉴权：无。请求体上限 16 KiB。成功 `201`。

| 字段 | 类型 | 必填 | 说明 |
| --- | --- | --- | --- |
| `email` | string | 是 | 必须邮箱形态（不能是纯数字历史账号） |
| `password` | string | 是 | 长度 ≥ 8 且 ≤ 200 |
| `qq` | string | 是 | 5–12 位纯数字 |
| `code` | string | 条件 | 仅当站点要求注册邮箱验证时必填（字段名与 `/auth/login/code` 一致） |

响应 `data`：`accountId`(string)、`email`(string)、`qq`(string)、`status`(string，实际库状态)、`plans`(array，恒 `[]`)、`message`(string，恒 `"注册成功，账号已可直接登录。购买套餐后即可连接。"`)、`serverTime`(int64)。

失败（逐字）：`registration_disabled` + "本站暂未开放注册。"；`rate_limited` + "注册过于频繁，请稍后再试。"；`invalid_request` + 下列之一 ——
`"请填写正确的邮箱地址。"`（`normalizeAccountID` 失败）、`"请使用邮箱注册。"`（纯数字账号）、`"密码至少 8 位。"`、`"密码过长。"`、`"请填写 5–12 位的 QQ 号 —— 它用于联系你与唯一标识账号。"`、`"该邮箱已注册，请直接登录或找回密码。"`、`"该 QQ 号已绑定其他账号。"`、`"本站暂未开放邀请码。"`、`"邀请码不存在，请核对后重试（它区分大小写，但大小写不影响使用）。"`、`"请先获取并填写邮箱验证码。"`；`forbidden` + `"本站要求邮箱验证后才能注册，但邮件服务当前不可用。请稍后再试，或联系站点管理员。"`；`unauthorized` + `"验证码不正确或已过期，请重新获取。"`；`rate_limited` + `"验证码错误次数过多，请重新获取。"`。

### POST /api/v1/auth/login

- 鉴权：无。请求体上限 16 KiB。成功 `200`。

| 字段 | 类型 | 必填 | 说明 |
| --- | --- | --- | --- |
| `email` | string | 是 | 优先取 `email`；为空则取 `account` |
| `password` | string | 是 | 空 → `"请填写邮箱与密码。"`；> 200 → `"密码过长。"` |
| `deviceId` | string | 是 | 必须是 `d_` + 32 位小写 hex |

响应 `data`：

| 字段 | 类型 | 说明 |
| --- | --- | --- |
| `token` | string | 64 位小写 hex 会话令牌 |
| `expiresAt` | int64 | Unix 秒，= now + 30 天 |
| `account` | object | `email`,`qq`,`planCount`(int),`subscriptionCount`(int),`status`,`logPersist`(bool) |
| `device` | object | `deviceId`,`status`,`name` |
| `serverTime` | int64 | Unix 秒（供客户端校准 `ts`） |

失败（逐字）：`invalid_request` + `"请填写正确的邮箱地址。"`/`"请填写邮箱与密码。"`/`"密码过长。"`/`"deviceId 格式不正确。"`；`rate_limited` + `"登录失败次数过多，请 15 分钟后再试。"`；`device_not_active` + `"设备未注册，请重新打开客户端。"`；`device_not_active` + `"该设备已被封禁。"`；`unauthorized` + `"账号或密码不正确。"`（账号不存在与密码错误不区分）；`account_pending` + `"账号已注册成功，正在等待审核。"`；`account_banned` + `BanMessage()`（原因文案，可能追加 `（约 X 后自动解封）`；无原因时为 `"账号已被临时封禁，请稍后再试或联系客服。"`）；`account_disabled` + "该账号已被停用。"；`forbidden` + `"这台设备已经登录过别的账号了。一台设备只能绑定一个账号 —— 请改用你原来的账号登录，或者换一台设备。"`。

### POST /api/v1/auth/code

- 鉴权：无。请求体上限 16 KiB。成功 `200`。

| 字段 | 类型 | 必填 | 说明 |
| --- | --- | --- | --- |
| `email` | string | 是 | 用途固定为登录（`purposeLogin`），**不接受**调用方指定 purpose |

响应 `data`：`sent`(bool，恒 `true`)、`message`(string，恒 `"如果该邮箱已注册，验证码已发出，请查收（含垃圾箱）。"`)、`resendAfter`(int，= `EmailCodeResendSeconds()`)、`serverTime`(int64)。

无论邮箱是否注册、是否被限流（IP/重发冷却/每日上限），**响应体与状态码都相同**，且都补齐 `emailCodeResponseFloor = 2s`。

失败（逐字）：`forbidden` + `"本站没有开启邮箱验证码（或邮件配置不完整）。请改用密码登录，或联系站点管理员。"`；`invalid_request` + `"请填写正确的邮箱地址。"`；`invalid_request` + `"该邮箱已经注册过了，请直接登录，或用「找回密码」重设密码。"`（**仅注册用途**会出现；本端点用的是登录用途，不会命中）。

### POST /api/v1/auth/login/code

- 鉴权：无。请求体上限 16 KiB。成功 `200`，响应体与密码登录**逐字段一致**。

| 字段 | 类型 | 必填 | 说明 |
| --- | --- | --- | --- |
| `email` | string | 是 | 邮箱形态 |
| `code` | string | 是 | 6 位验证码 |
| `deviceId` | string | 是 | `d_` + 32 位小写 hex |

失败（逐字）：`forbidden` + `"本站未开启验证码登录，请用密码登录。"`；`invalid_request` + `"请填写正确的邮箱地址。"`/`"deviceId 格式不正确。"`/`"请填写验证码。"`；`unauthorized` + `"账号不存在，请重新注册。"`/`"验证码不正确或已过期，请重新获取。"`；`rate_limited` + `"验证码错误次数过多，请重新获取。"`；其余门禁错误同密码登录。

### POST /api/v1/auth/logout

- 鉴权：`Authorization: Bearer <token>`。
- 请求体：无（不读 body）。
- 成功：`200`，`data` = `{"revoked":true,"accountId":"<账号标识>"}`。
- 失败：无令牌/令牌无效/过期 → `401` `unauthorized`（带 `WWW-Authenticate`）；非 POST → 405。

### GET /api/v1/account

- 鉴权：Bearer。请求体：无。成功 `200`。

| 字段 | 类型 | 说明 |
| --- | --- | --- |
| `email` | string | 账号标识 |
| `qq` | string | QQ 号 |
| `status` | string | 账号状态 |
| `deviceLimit` | int | 设备数上限 |
| `activeDevices` | int | 已激活设备数 |
| `createdAt` | int64 | 注册时间（Unix 秒） |
| `trafficUsedBytes` | int64 | 该账号全时段上报用量（0 = 还没上报） |
| `device.deviceId` | string | 当前请求设备 |
| `device.status` | string | 设备状态 |
| `device.name` | string | 设备名 |
| `device.platform` | string | 平台 |
| `device.activatedAt` | string\|null | **ISO-8601 字符串**（不是 Unix 秒），空值出 `null` |
| `device.isCurrent` | bool | 是否当前请求设备 |
| `plans` | array | 见下 |
| `notice` | string | 无套餐时的提示；有套餐为空串 |
| `serverTime` | int64 | Unix 秒 |
| `logPersist` | bool | 服务端是否允许该账号把诊断日志落盘 |
| `logUploadRequested` | bool | 站长是否要求现在上传日志 |
| `invite` | object | `omitempty`，`enabled`,`code`,`link`,`invitedCount`(int),`notice`,`inviterReward`,`inviteeReward` |

`plans[]` 字段（顺序即结构体顺序）：`id`(string)、`grantId`(string)、`title`(string)、`planName`(string)、`serviceStatus`(string)、`enabled`(bool)、`expiresAt`(string，RFC3339 UTC，0 时为空串)、`remainingDays`(int\|null)、`trafficLimitBytes`(int64)、`usedBytes`(int64\|null)、`remainingBytes`(int64\|null)、`usedPercent`(float64\|null)、`usageUpdatedAt`(int64\|null)、`deviceLimit`(int)、`activeDevices`(int)、`canConnect`(bool)、`denyReason`(string\|null，**始终存在**)。

`denyReason` 取值：`"maintenance"`/`"stopped"`/`"disabled"`（服务状态优先）、`"expired"`、`"quota_exceeded"`、`"device_blocked"`、`"device_not_active"`，否则 `null`。

`notice` 取值：有套餐 → `""`；`status=="pending"` → `"账号正在等待审核，通过后重新登录即可连接。"`；否则 → `"还没有可用的套餐，请先购买套餐。"`。

副作用：读取本接口会**按需生成**邀请码（`EnsureInviteCode` 幂等）。

失败：`401` `unauthorized`；`500` `internal_error`；非 GET → 405。

### POST /api/v1/connection/heartbeat

- 鉴权：Bearer。请求体上限 **4096 字节**，且可完全为空；解析失败**不报错**（按无字段处理）。

| 字段 | 类型 | 必填 | 说明 |
| --- | --- | --- | --- |
| `usedBytes` | int64 | 否 | 客户端内核的代理流量累计值（不是差值）；≤0 则不计 |
| `clientVersion` | string | 否 | 非空则更新设备版本 |

成功 `200`，`data`：

| 字段 | 类型 | 说明 |
| --- | --- | --- |
| `addedSeconds` | int64 | 本次累加在线秒数，单次上限 `heartbeatMaxGapSeconds = 180` |
| `todaySeconds` | int64 | 今日累计在线秒数 |
| `addedBytes` | int64 | 本次累加流量 |
| `todayBytes` | int64 | 今日累计流量 |
| `serverTime` | int64 | Unix 秒 |

失败：`401` `unauthorized`；`device_not_active` + `"设备信息缺失，请重新登录。"`；非 POST → 405。

### POST /api/v1/config

- 鉴权：Bearer（且 body 的 `deviceId` 必须与令牌绑定设备一致）。请求体上限 16 KiB。成功 `200`。

请求字段：

| 字段 | 类型 | 必填 | 说明 |
| --- | --- | --- | --- |
| `deviceId` | string | 是 | 必须等于会话设备，否则 `forbidden` |
| `planId` | string | 是 | 支持 `g_xxx` 与纯数字字符串（数字会被转成十进制字符串，非科学计数法） |
| `nonce` | string | 是 | 16..64 字符、仅 hex、一次性 |
| `ts` | int64 | 是 | Unix 秒；也接受字符串形态 |
| `format` | string | 否 | `clash`（默认）/ `singbox` / `sing-box` |
| `node` | string | 否 | 节点选择（由 `clashcfg.ApplyClientSelection` 校验） |
| `mode` | string | 否 | 模式选择（同上） |

校验顺序（源码注释声明"顺序不能变"，全部在解密与拉上游之前）：

1. `deviceId != session.Device.DeviceID` → `403` `forbidden` + `"请求的设备与登录设备不一致。"`
2. 设备状态非 `active`：`blocked` → `403` `device_not_active` + `"该设备已被封禁。"`；其它 → `403` `device_not_active`（默认文案）
3. `ts == 0` → `400` `invalid_request` + `"缺少时间戳。"`；`|now - ts| > 300` → `400` `invalid_request` + `"客户端时间与服务端相差过大，请校准系统时间。"`
4. `nonce` 长度/字符不合法 → `400` `invalid_request` + `"nonce 格式不正确。"`；重放（`ConsumeNonce` 不新鲜）→ `400` `invalid_request` + `"请求已失效，请重试。"`
5. `planId` 为空 → `400` `invalid_request` + `"请选择套餐。"`；授权不存在且账号无任何套餐 → `403` `no_plan`；授权存在性问题 → `404` `not_found` + `"套餐不存在或已被撤销。"`
6. 邀请奖励叠加 → 设备数与在线门禁（`denyToError` 映射：expired → `account_expired`；quota_exceeded → `quota_exceeded`；stopped → `forbidden` + `"该套餐已停止服务。"`；maintenance → `forbidden` + `"该套餐正在维护，请稍后再试。"`；disabled → `forbidden` + `"该套餐已停用。"`；device_not_active → `device_not_active`；device_blocked → `device_not_active` + `"该设备已被封禁。"`；default → `forbidden`）
7. 在线排队 → 可能 `503` `queue_full`（带排队附加字段）
8. 拉上游失败 → `502` `upstream_error`；节点/模式输入非法 → `400` `invalid_request` + `err.Error()`；上游其它失败 → `500` `internal_error`
9. `format` 归一化（小写 + 去空白，空 → `clash`）；`singbox`/`sing-box` 转换失败 → `502` `upstream_error`；未知格式 → `400` `invalid_request` + `服务端不支持配置格式「<format>」。`

响应 `data`（字段顺序即 JSON 顺序，全部必出现）：

| 字段 | 类型 | 说明 |
| --- | --- | --- |
| `alg` | string | 恒 `"x25519-hkdf-sha256-aes256gcm"` |
| `info` | string | 恒 `"cncp/v1/config"`（HKDF-SHA256 的 info） |
| `deviceId` | string | 回显 |
| `planId` | string | 回显（已 TrimSpace 的输入值） |
| `ephPub` | string | 服务端临时 X25519 公钥，base64(32B) |
| `iv` | string | AES-GCM nonce，base64(12B) |
| `tag` | string | AES-GCM 认证标签，base64(16B) |
| `ciphertext` | string | 配置密文，base64（GCM 无 AAD） |
| `configHash` | string | `hex(sha256(明文配置))` |
| `issuedAt` | int64 | Unix 秒（= 本次请求时刻） |
| `expiresAt` | int64 | `issuedAt + 120` |
| `nodeCount` | int | `len(proxyNames)` |
| `proxyNames` | []string | 节点名列表 |
| `appliedNode` | string | 实际生效的节点选择 |
| `appliedMode` | string | 实际生效的模式选择 |
| `format` | string | 归一化后的格式 |
| `serverTime` | int64 | Unix 秒 |

密钥派生：客户端用自己设备私钥 × `ephPub` 得共享密钥，经 HKDF-SHA256（info = `"cncp/v1/config"`）导出 32 字节 AES-256 密钥，用 `iv` + `tag` 解 `ciphertext`。所有二进制字段均为 `base64.StdEncoding`。`ciphertext` 解出后应校验 `sha256` 与 `configHash` 一致。

非 POST → 405（`Allow: POST`）。

### POST /api/v1/connect-password/verify

- 鉴权：Bearer。请求体上限 16 KiB。成功 `200` → `data` = `{"ok":true}`。

| 字段 | 类型 | 必填 | 说明 |
| --- | --- | --- | --- |
| `password` | string | 否 | 提交的连接密码；服务端 TrimSpace 后恒定时间比较（各自 SHA-256 后 `ConstantTimeCompare`） |

功能未开启（设置 `connect_password_enabled` 为假或密码为空）时**恒成功**，客户端可无脑调用。

失败：`403` `connect_password_invalid` + `"连接密码不正确，请重新输入。"`；`429` `rate_limited` + `"密码错误次数过多，请稍后再试。"`；`401` `unauthorized`；非 POST → 405。

### POST /api/v1/report

- 鉴权：Bearer。请求体上限 96 KiB。成功 **202**。

| 字段 | 类型 | 必填 | 说明 |
| --- | --- | --- | --- |
| `platform` | string | 否 | 原样入库 |
| `clientVersion` | string | 否 | 原样入库 |
| `stage` | string | 否 | 代码未校验取值，原样入库 |
| `message` | string | 否 | 服务端再次 `ScrubReport` 脱敏；**不做长度截断**（截断在存储侧按条数保留最近 N 条） |

响应 `data`：`accepted`(bool，恒 `true`)、`serverTime`(int64)；超限时额外 `dropped`(bool，`true`) —— 仍然 202，不写库。

失败：`401` `unauthorized`；`500` `internal_error`；非 POST → 405。

### POST /api/v1/log

- 鉴权：Bearer，且账号需被授权（`accounts.log_enabled`）。请求体上限 768 KiB。

| 字段 | 类型 | 必填 | 说明 |
| --- | --- | --- | --- |
| `platform` | string | 否 | 原样存 |
| `clientVersion` | string | 否 | 原样存 |
| `content` | string | 是 | 整份日志正文；截断到 `MaxClientLogBytes = 512 * 1024` |

成功 `200`，`data` = `{"saved":true,"sizeBytes":<int，截断后长度>,"serverTime":<int64>}`。

失败：`403` `forbidden` + `"该账号没有被授权上传日志。"`；`400` `invalid_request` + `"日志内容为空。"`；`401` `unauthorized`；非 POST → **404** `not_found`（该路径不在 `exportedRoutes` 表里，方法不符会落到兜底 404，而不是 405 —— 代码即如此）。

### 兜底 GET/POST/... /api/v1/*

`mux.HandleFunc("/api/v1/", h.handleNotFound)`：

1. 去掉末尾 `/` 后查 `exportedRoutes`（`/api/v1/meta`、`/api/v1/plans`、`/api/v1/stats`、`/api/v1/devices/register`、`/api/v1/auth/register`、`/api/v1/auth/login`、`/api/v1/auth/code`、`/api/v1/auth/login/code`、`/api/v1/auth/logout`、`/api/v1/account`、`/api/v1/connection/heartbeat`、`/api/v1/config`、`/api/v1/report`）：命中但方法不符 → `405` + `Allow` + `method_not_allowed`。
2. 命中 `^/api/v1/devices/d_[a-f0-9]{32}$` 但方法不是 GET → `405` + `Allow: GET`。
3. 其余 → `404` `not_found` + `"资源不存在。"`。

因此 `/api/v1/log`、`/api/v1/connect-password/verify` 在方法用错时得到的是 **404 JSON**，不是 405（源码事实，非推测）。

## 关键示例

### 3.1 取设备公钥注册 + 登录（客户端首启）

```bash
curl -sS -X POST "https://your-site.example/api/v1/devices/register" \
-H "Authorization: Bearer" \
-H "User-Agent: ClashClient-Android/1.3.40" \
--data-binary '{"deviceId":"d_0123456789abcdef0123456789abcdef","keyId":"k1","publicKey":"<base64 32B>","name":"Pixel 7","platform":"android","appVersion":"1.3.40"}'
```

```json
{"ok":true,"data":{"deviceId":"d_0123456789abcdef0123456789abcdef","status":"pending","created":true,"serverTime":1760000000}}
```

### 3.2 取配置（加密信封）

```bash
curl -sS -X POST "https://your-site.example/api/v1/config" \
-H "Authorization: Bearer $TOKEN" \
--data-binary '{"deviceId":"d_0123456789abcdef0123456789abcdef","planId":"g_7","nonce":"9f2c4a1b8e3d5f60718293a4b5c6d7e8","ts":1760000000,"format":"clash","mode":"rule","node":"香港 01"}'
```

```json
{"ok":true,"data":{"alg":"x25519-hkdf-sha256-aes256gcm","info":"cncp/v1/config","deviceId":"d_0123456789abcdef0123456789abcdef","planId":"g_7","ephPub":"<base64 32B>","iv":"<base64 12B>","tag":"<base64 16B>","ciphertext":"<base64>","configHash":"<hex sha256>","issuedAt":1760000000,"expiresAt":1760000120,"nodeCount":42,"proxyNames":["香港 01","日本 02"],"appliedNode":"香港 01","appliedMode":"rule","format":"clash","serverTime":1760000000}}
```

### 3.3 在线已满

```json
{"ok":false,"error":{"code":"queue_full","message":"当前在线已满（200/200），你排在第 3 位（共 7 台设备在等），请稍后重试。","queuePosition":3,"queueSize":7,"online":200,"limit":200,"retryAfterSeconds":30}}
```

### 3.4 方法用错

```bash
curl -sS -i -X GET "https://your-site.example/api/v1/auth/logout"
```

```
HTTP/1.1 405 Method Not Allowed
Allow: POST
```

```json
{"ok":false,"error":{"code":"method_not_allowed","message":"请求方法不允许。"}}
```

---

---

## 静态资源


客户端登录页背景图与存活探针，不需要登录。



返回当前站点配置的背景图（客户端登录页用）。

| 项 | 说明 |
|---|---|
| 鉴权 | 无 |
| 方法 | `GET` / `HEAD` |
| 成功 | `200` + 图片字节；未配置背景图时 `404` |

### GET /healthz

存活探针。`200`，正文 `ok\n`，`Content-Type: text/plain; charset=utf-8`。
不需要任何凭据，可以直接接给监控。

---

---

## 附录：速查

| 接口组 | 前缀 | 鉴权 | 封套 |
|---|---|---|---|
| 客户端协议 | `/api/v1` | 客户端会话（除公开端点） | `{"ok":…,"data":…}` |
| 静态资源 | `/bg`、`/healthz` | 无 | 图片 / 纯文本 |

| 我该用哪个 | 场景 |
|---|---|
| `/api/v1` | 写客户端、做第三方登录接入 |
| `/bg` | 登录页背景图 |
| `/healthz` | 存活探针，接监控 |

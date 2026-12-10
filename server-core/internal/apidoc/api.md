# 接口文档

本页列出本站点对外提供的全部 HTTP 接口。文档由服务端内置，站点地址一变，下面所有
`{{.BaseURL}}` 就会自动跟着变，复制即用。

> 这份文档只描述**接口形状**。真正的权限控制在每条接口自己身上：客户端协议要客户端会话，
> 支付回调要 IP 白名单与签名，管理端 API 要 `adm_` 令牌加 IP 白名单，后台控制台要登录会话
> 加 CSRF 令牌。读得到文档不等于调得通接口。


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

- **会话令牌**：`cncpcrypto.IssueSessionToken` 生成 32 字节随机数的 hex，明文 token 为 **64 位小写十六进制**；服务端只存它的 SHA-256 hex（`HashSessionToken`）。
- 传输：`Authorization: Bearer <token>`，前缀比较用 `EqualFold("bearer ")`，要求头部长度 > 7；`authenticate` **只**认这个头。
- 也接受查询参数 `?token=`，但仅测速两个接口使用（`bearerToken` 的兜底），面板接口不走它。
- TTL：`SessionTTL = 30 * 24 * time.Hour`；`expiresAt` 是 Unix 秒。过期会话在 `Authenticate` 里被撤销并回 `unauthorized`。
- 设备 id 形态：`ValidDeviceID` = 前缀 `d_` + 32 位小写 hex，**总长 34**。
- 需要 Bearer 的端点：`/api/v1/auth/logout`、`/api/v1/account`、`/api/v1/connection/heartbeat`、`/api/v1/config`、`/api/v1/connect-password/verify`、`/api/v1/report`、`/api/v1/log`。
- 测速端点用独立令牌 `speedtest_token`（设置项），**不是**会话令牌；该设置为空时接口等于关闭（`speedtestTokenMatches` 返回 false），回 `unauthorized`。

### 1.4 限流与防重放

| 项 | 规则 | 超限表现 |
| --- | --- | --- |
| 登录失败 | key = `IP + "|" + accountID`，窗口 `LoginFailWindow = 15 * time.Minute`，上限 `LoginFailLimit = 5` | 429 `rate_limited` + "登录失败次数过多，请 15 分钟后再试。" |
| 发码（每 IP） | `EmailCodeHourlyIPLimit = 20` / 小时 | **静默成功**（补齐响应时间后返回 sent=true） |
| 发码（同邮箱重发） | 设置 `email_code_resend_seconds`，默认 60，夹取 30..3600 | 静默成功 |
| 发码（同邮箱每日） | 设置 `email_code_daily_limit`，默认 10，夹取 1..50 | 静默成功 |
| 验证码校验 | `emailCodeMaxAttempts = 5` | 429 `rate_limited` + "验证码错误次数过多，请重新获取。" |
| 发码响应时间 | `emailCodeResponseFloor = 2 * time.Second`（成功与所有静默分支都补齐） | — |
| 错误上报 | 每账号 1 小时 10 条 | 仍 202，`dropped: true` |
| 自助注册 | 每 IP 每小时 `registrationHourlyLimit = 5` 次成功注册（key = IP，与网页注册共用） | 429 `rate_limited` + "注册过于频繁，请稍后再试。" |
| 连接密码 | key = `"connect-password:" + deviceID`，窗口 15 分钟，上限 `connectPasswordFailLimit = 10` | 429 `rate_limited` + "密码错误次数过多，请稍后再试。" |
| 在线排队 | 设置 `max_online_connections`（空/非法/<0 视为 0 = 不限）；在线窗口 `onlineWindow = 5 * time.Minute` | 503 `queue_full` |

所有限速表查询失败时一律**放行**（宁可暂时不限速，也不让故障变成全站拒绝）。

防重放（仅 `/api/v1/config`）：`ts` 与服务器时间差 > `TimestampSkew = 300s` 拒绝；`nonce` 16..64 字符、仅 `0-9a-fA-F`、一次性，保留窗口 `NonceWindow = 10 * time.Minute`。

### 1.5 请求体大小上限

| 端点 | 上限 | 常量 |
| --- | --- | --- |
| 所有 `readJSON` 端点 | 16 KiB | `maxRequestBody = 16 * 1024` |
| `POST /api/v1/report`、`POST /api/v1/speedtest/report` | 96 KiB | `maxReportBody = 96 * 1024` |
| `POST /api/v1/log` | 768 KiB | `maxClientLogBody = 768 * 1024` |
| `POST /api/v1/connection/heartbeat` | 4096 字节 | `io.LimitReader(request.Body, 4096)` |
| `/s/{slug}`、`/bg` | 无请求体 | — |

超限/读失败的文案（均 `invalid_request`）：`"请求内容过大。"`（`ContentLength > limit` 或读到 `limit+1` 字节）、`"无法读取请求内容。"`、`"请求体必须是 JSON。"`（去空白后为空）、`"JSON 格式不正确。"`（`json.Unmarshal` 失败到 `map[string]any`）。

### 1.6 请求头约定

- `Content-Type`：服务端**不校验**，只要 body 是合法 JSON 即可（代码未校验 Content-Type）。
- `User-Agent`：不影响鉴权，但决定两件事 ——（a）`/api/v1`（meta）按 UA 选平台更新说明与安卓完整性哈希；（b）设备注册时 `appVersion` 缺失则从 UA 兜底。
  - 安卓：`ClashClient-Android/<版本>`；Windows：`ClashClient/<版本>`；`parseClientVersion` 只认安卓，`clientVersionFromUA` 两个都认。
- 无 `X-Device-Id`、无请求签名、无 nonce 头：设备身份来自 body 的 `deviceId` 与 `Authorization` 里的会话。
- 只有显式开启信任代理时（`--trust-proxy`）才采信 `X-Forwarded-For`（取第一段）与 `X-Real-IP`，否则用 `RemoteAddr`。

### 1.7 服务端 HTTP 参数

`ReadHeaderTimeout 10s`、`ReadTimeout 30s`、`WriteTimeout 60s`、`IdleTimeout 120s`、`MaxHeaderBytes 16*1024`。

---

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
| `debugLoginAllowlist` | string | 可选 | `omitempty` |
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

### GET /api/v1/speedtest/plan

- 鉴权：测速令牌 —— `Authorization: Bearer <speedtest_token>` 或 `?token=<speedtest_token>`；设置为空则一律 `401` `unauthorized`。
- 请求体：无。成功 `200`。

| 字段 | 类型 | 说明 |
| --- | --- | --- |
| `enabled` | bool | 测速功能是否开启（关闭时只回前几个字段，`slots` 为 null） |
| `serverTime` | int64 | Unix 秒 |
| `slots` | array | 元素 `at`(string)、`label`(string)、`nextAt`(int64)、`due`(bool)；站长点「立即测速」时最前面插一条 `at:"手动"` |
| `rankTtlHours` | int | 设置 `speedtest_rank_ttl_hours`，默认 12，范围 1..720 |
| `latestRunAt` | int64 | 上一轮完成时间 |
| `latestSlot` | string | 上一轮班次名 |

`due` 三个条件缺一不可：班次时间已到、上一轮完成时间早于该班次、距班次不超过 `speedtestMissWindow = 6h`。

失败：`401` `unauthorized`（令牌不符/未配置）；非 GET → 404（同上，路径不在 `exportedRoutes`）。

### POST /api/v1/speedtest/report

- 鉴权：同上测速令牌。请求体上限 96 KiB。成功 `200`。

| 字段 | 类型 | 必填 | 说明 |
| --- | --- | --- | --- |
| `slot` | string | 否 | 班次名，TrimSpace 后入库 |
| `agent` | string | 否 | 测速机标识 |
| `note` | string | 否 | 备注，TrimSpace |
| `startedAt` | int64 | 否 | ≤0 用服务端当前时间 |
| `finishedAt` | int64 | 否 | ≤0 用服务端当前时间 |
| `samples` | array | 是 | 见下 |

`samples[]`：`name`(string，TrimSpace 后为空的样本被跳过)、`endpoint`(string)、`avgBps`(int64，<0 归 0)、`maxBps`(int64，< avgBps 时取 avgBps)、`bytes`(int64)、`durationMs`(int64)、`latencyMs`(int64)。

响应 `data`：`accepted`(int，实际接受的样本数)、`serverTime`(int64)。收到上报后清空 `speedtest_force_run` 并只保留最近 20 轮。

失败（逐字）：`403` `forbidden` + `"测速功能未开启。"`；`400` `invalid_request` + `"这一轮没有任何节点结果。"`；`400` `invalid_request` + `"一轮最多 500 个节点。"`（`fmt.Sprintf("一轮最多 %d 个节点。", speedtestMaxSamples)`）；`400` `invalid_request` + `"所有样本都缺少节点名。"`；`401` `unauthorized`。

### 兜底 GET/POST/... /api/v1/*

`mux.HandleFunc("/api/v1/", h.handleNotFound)`：

1. 去掉末尾 `/` 后查 `exportedRoutes`（`/api/v1/meta`、`/api/v1/plans`、`/api/v1/stats`、`/api/v1/devices/register`、`/api/v1/auth/register`、`/api/v1/auth/login`、`/api/v1/auth/code`、`/api/v1/auth/login/code`、`/api/v1/auth/logout`、`/api/v1/account`、`/api/v1/connection/heartbeat`、`/api/v1/config`、`/api/v1/report`）：命中但方法不符 → `405` + `Allow` + `method_not_allowed`。
2. 命中 `^/api/v1/devices/d_[a-f0-9]{32}$` 但方法不是 GET → `405` + `Allow: GET`。
3. 其余 → `404` `not_found` + `"资源不存在。"`。

因此 `/api/v1/log`、`/api/v1/connect-password/verify`、`/api/v1/speedtest/plan`、`/api/v1/speedtest/report` 在方法用错时得到的是 **404 JSON**，不是 405（源码事实，非推测）。

## 关键示例

### 3.1 取设备公钥注册 + 登录（客户端首启）

```bash
curl -sS -X POST "{{.BaseURL}}/api/v1/devices/register" \
  -H "Authorization: Bearer" \
  -H "User-Agent: ClashClient-Android/1.3.40" \
  --data-binary '{"deviceId":"d_0123456789abcdef0123456789abcdef","keyId":"k1","publicKey":"<base64 32B>","name":"Pixel 7","platform":"android","appVersion":"1.3.40"}'
```

```json
{"ok":true,"data":{"deviceId":"d_0123456789abcdef0123456789abcdef","status":"pending","created":true,"serverTime":1760000000}}
```

### 3.2 取配置（加密信封）

```bash
curl -sS -X POST "{{.BaseURL}}/api/v1/config" \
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

### 3.4 公开订阅

```bash
curl -sS -D - -o sub.yaml "{{.BaseURL}}/s/abc123def456"
```

```
HTTP/1.1 200 OK
Content-Type: text/yaml; charset=utf-8
Content-Disposition: attachment; filename="Clash-Node.yaml"; filename*=UTF-8''Clash%20Node
Profile-Title: base64,Q2xhc2ggTm9kZQ==
Cache-Control: no-store, no-cache, must-revalidate
subscription-userinfo: upload=0; download=1073741824; total=107374182400; expire=1791536000
```

### 3.5 方法用错

```bash
curl -sS -i -X GET "{{.BaseURL}}/api/v1/auth/logout"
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

## 公开订阅与静态资源

这一组不需要登录，是给 Clash / sing-box / Shadowrocket 这类客户端直接拉的。

### GET /s/{slug}

拉取一条公开订阅的配置。

| 项 | 说明 |
|---|---|
| 路径参数 | `slug` —— 公开路径，后台「订阅链接」里配的那一段 |
| 鉴权 | 无（链接本身就是凭据；访问密码是链接级设置，见下） |
| 请求体 | 无 |
| 方法 | `GET` / `HEAD`；其它方法回 `405` + `Allow: GET, HEAD` |

成功时 `200`，响应头固定为：

```
Content-Type: text/yaml; charset=utf-8
Content-Disposition: attachment; filename="<ascii>.yaml"; filename*=UTF-8''<urlencoded>
Profile-Title: base64:<base64(标题)>
Cache-Control: no-store, no-cache, must-revalidate
Pragma: no-cache
X-Robots-Tag: noindex, nofollow, noarchive
subscription-userinfo: upload=0; download=<已用字节>; total=<总额度字节>; expire=<到期 Unix 秒，0 表示不限期>
profile-update-interval: <可选，客户端刷新间隔>
```

`subscription-userinfo` 是 Clash 生态的约定头，客户端靠它显示「已用 / 剩余 / 到期」。
`expire` 是 **Unix 秒**，不是日期字符串。

`HEAD` 只回头不回体，用来让客户端探测链接是否还有效。

失败时**一律是纯文本**（不是 JSON），状态码与正文固定如下：

| 状态 | 正文 | 含义 |
|---|---|---|
| `403` | `Subscription access denied.` | 链接设了访问密码，或设备指纹/额度被拒 |
| `403` | `Subscription stopped.` | 链接被停用 |
| `404` | `Not Found` | slug 不存在 |
| `502` | `Subscription temporarily unavailable.` | 上游拉取失败 / 缓存与回源都拿不到 |
| `502` | `Subscription filtering failed.` | 节点筛选或改写过程中出错 |
| `503` | `Subscription maintenance.` | 链接处于维护状态，同时带 `Retry-After: 3600` |

示例：

```
curl -sS -D - "{{.BaseURL}}/s/your-slug" -o config.yaml
```

### GET /bg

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

## 支付回调接口 /pay

这一组供**发卡网 / 收银台**调用，不是给终端用户用的。两条硬前提：

1. **来源 IP 必须在白名单里**（设置项 `pay_allowed_cidrs`）。留空会退回默认值
   `127.0.0.0/8,::1/128,10.0.0.0/8,172.16.0.0/12,192.168.0.0/16` —— 也就是说
   **公网支付平台直接回调会被 403 挡住**，必须由内网的发卡网代收转发，或显式加白。
2. 除 `/pay/notify` 外都要带 `Authorization: Bearer <API 令牌>`（后台「API 令牌」生成）。

IP 取值顺序：`X-Real-IP` → `X-Forwarded-For` 第一段 → `RemoteAddr`；被拒时回
`403` 纯文本 `pay restricted to local network`。

### 通用：签名与封套

`/pay/notify` 需要验签，其余端点只验 IP + Bearer。

签名密钥是设置项 **`pay_secret`**；算法由 `pay_sign_type` 决定，默认 `md5`，
取值为 `hmac-sha256` / `hmac_sha256` / `hmacsha256` / `sha256` 时走 HMAC。

签名原串的拼法：

```
把除 sign / signature / hash / sign_type 之外的所有参数，剔除空值，
按「键名升序」排成 k1=v1&k2=v2&…
```

- `md5`：`hex(md5(原串 + "&key=" + pay_secret))`
- `hmac-sha256`：`hex(hmac_sha256(pay_secret, 原串))` —— **不再追加 `&key=`**

签名字段名可以是 `sign`、`signature` 或 `hash`，比对时两边都转小写，大写十六进制也认。
验签失败回 `401` 纯文本 `bad sign`。

> 这一组**没有时间戳、没有 nonce**。重放防护完全依赖订单状态机：`/pay/notify`
> 只对 `status <> 'paid'` 的订单生效，同一 `order_no` 重复通知只会开一次卡。
> 同一 `trade_no` 配不同 `order_no` 会被当成两笔独立订单 —— **订单号才是幂等键**。

非 `/pay/notify` 的响应统一是封套：

```json
{ "ok": true, "data": { } }
```

```json
{ "ok": false, "error": { "code": "invalid_request", "message": "缺少套餐 plan" } }
```

### GET|POST /pay/notify

接收支付平台的异步通知，验签通过后发货（开通 / 续费套餐）。

| 参数 | 类型 | 必填 | 说明 |
|---|---|---|---|
| `order_no` 等 | string | 是 | 订单号；别名 `out_trade_no`、`order_no`、`trade_order_no`、`merchant_order_no` |
| `status` 等 | string | 否 | 支付状态；取值见下 |
| `trade_no` | string | 否 | 平台流水号，写进订单备查 |
| `sign` | string | 是 | 签名，见上 |

参数来源合并 `query` + `form` + JSON body，总大小上限 **32 KiB**。
订单号缺失回 `400` 纯文本 `missing order_no`。

判定为「已支付」的状态值（不区分大小写，逐字）：

```
trade_success  trade_finished  success  succeed  paid
pay_success  payment_success  1  true  ok  completed  complete
```

- 命中且订单从未支付 → 原子地把订单置为 `paid`（`UPDATE … WHERE status <> 'paid'`），
  只有真正改到一行的那个请求会发货；重复通知直接回成功。
- 命中但发货过程出错 → 订单退回 `pending`（清 `paid_at` / `trade_no` / `grant_id`），
  回 `500` 纯文本 `fulfill failed`，让平台重试。
- 没命中（未支付）→ 只把平台原状态写进订单备注，仍然回 `200`。
- 订单不存在但带了 `account` / `email` / `qq` → 现场补建一条 `pending` 订单继续处理；
  否则回 `404` 纯文本 `order not found`。

成功响应是纯文本，内容取自设置项 `pay_success_text`，默认 `success`。
其它可能的错误：`503 pay disabled`、`400 bad request`、`500 claim failed` /
`load order failed` / `save order failed`。

> 自动开号时生成的口令是随机且**不保存明文**的 —— 用户拿不到密码。
> 要让买家拿到初始口令，必须走 `/pay/account`，不要指望 notify。

### POST /pay/create

建一笔待支付订单。

| 参数 | 类型 | 必填 | 说明 |
|---|---|---|---|
| `account` | string | 是 | 账号（邮箱或 QQ 号）；缺失回 `422` `缺少账号 account` |
| `plan` | string | 是 | 套餐名或数字 ID；缺失回 `422` `缺少套餐 plan`，不存在回 `422` `套餐 "xxx" 不存在` |

只接受 JSON body。成功 `201`：

```json
{
  "ok": true,
  "data": {
    "order_no": "P20261122001300A1B2C3D4",
    "status": "pending",
    "notify_url": "/pay/notify"
  }
}
```

订单号为 `P` + `yyyyMMddHHmmss` + 8 位大写十六进制。
`notify_url` 是**相对路径**，拼给支付平台时要自己补上站点地址。

### GET|POST /pay/order

查订单。

| 参数 | 位置 | 说明 |
|---|---|---|
| `order_no` | GET 用 query；POST 用 query，取不到再读 body 的 `order_no` / `out_trade_no` | 订单号 |

`200` 返回订单对象：`order_no`、`trade_no`、`account_id`、`plan_id`、`plan_name`、
`duration_days`、`amount_cents`、`amount_yuan`、`status`、`grant_id`、`note`、
`created_at`、`paid_at`。不存在回 `404` `订单不存在`。

### GET|POST /pay/grant

查这笔订单发出去的套餐（只读）。

`200` 返回：`grant_id`、`title`、`service_status`、`device_limit`、
`traffic_limit_bytes`、`traffic_limit_gb`、`used_bytes`、`used_gb`、
`remaining_bytes`、`remaining_gb`、`unlimited_traffic`、
`expires_at`（RFC3339）、`expires_at_unix`、`traffic_reset_at`、`reset_mode`。

还没发货回 `404` `该订单还没有发放套餐`；套餐记录被删回 `404` `套餐记录不存在`。

### GET /pay/plans

列出可售套餐（含未上架，由 `listed` 字段区分）。

```json
{
  "ok": true,
  "data": {
    "total": 3,
    "plans": [
      {
        "id": 6,
        "name": "month",
        "title": "包月",
        "price_cents": 1500,
        "price_yuan": 15,
        "duration_days": 30,
        "device_limit": 3,
        "traffic_limit_gb": 100,
        "traffic_limit_bytes": 107374182400,
        "reset_mode": "monthly",
        "reset_day": 1,
        "reset_interval_days": 0,
        "service_status": "normal",
        "listed": true
      }
    ]
  }
}
```

`reset_mode` 取 `none` / `daily` / `monthly` / `interval`，配合 `reset_day`（1–28）
与 `reset_interval_days` 描述「流量什么时候归零」。

### POST /pay/account

确保账号存在，必要时创建，并把初始口令返回给发卡网。

| 参数 | 类型 | 必填 | 说明 |
|---|---|---|---|
| `account` | string | 是 | 邮箱或 QQ 号 |
| `create` | bool | 否 | 默认 `true`；显式 `false` 时账号不存在就回 `404` `账号不存在` |
| `password` | string | 否 | 指定口令，至少 8 位，否则 `422` `密码至少 8 位。` |

- 账号已存在 → `200`，`{"exists": true, "created": false, "password": ""}`，**绝不改密**。
- 新建 → `201`，返回明文初始口令（16 位，去掉了容易看错的 `I`/`O`/`0`/`1`/`l`）。

### GET /pay/account

| 参数 | 说明 |
|---|---|
| `account` 或 `account_id` | 二选一 |

`200` 返回账号摘要，含 `password_set`（是否已设登录口令）。
账号不存在回 `404` `账号不存在`。

### POST /pay/account/password

设置（或按需覆盖）账号口令。

| 参数 | 类型 | 必填 | 说明 |
|---|---|---|---|
| `account` | string | 是 | 账号 |
| `password` | string | 是 | 新口令，至少 8 位 |
| `overwrite` | bool | 否 | **默认 `true`**；显式 `false` 时已有口令则不改 |

三种结果都回 `200`：

- 改动成功 → `changed: true`，并注销该账号的全部现有会话（`sessions_revoked`）。
- 口令本来就一样 → `changed: false`，`note: "口令已一致，未做修改。"`
- 已有口令且 `overwrite=false` → `changed: false`，`note: "账号已有密码，overwrite=false 保持原样。"`

### POST /pay/account/verify

校验账号口令，**没有副作用**。

| 参数 | 类型 | 必填 |
|---|---|---|
| `account` | string | 是 |
| `password` | string | 是 |

`200` + `{"matched": true|false}` —— 口令错也回 200，靠 `matched` 判断。
缺 `password` 回 `422` `缺少口令 password`；账号不存在回 `404` `账号不存在。`
（带 `data.exists=false`、`data.matched=false`）。

---

## 管理端 API /admin-api/v1

给**自己的运维系统**用的接口：可以管账号、设备、套餐、上游、订阅链接、筛选模板、改写档案、
设置、发布与测速。和后台网页用的是同一份数据，但走令牌鉴权，不依赖浏览器会话。

### 通用约定

**基址** `{{.BaseURL}}/admin-api/v1`

**鉴权分两层，顺序固定：先 IP 白名单，再令牌。**

| 项 | 规则 |
|---|---|
| 令牌来源 | `Authorization: Bearer <令牌>`；这个头缺失时才回退读 `X-API-Key` |
| 令牌形态 | `adm_` + 24 字节随机数的 hex，只存 sha256；设置键 `admin_api_token_hash` |
| 未配置 | `admin_api_token_hash` 为空 ⇒ 一切请求 401（没生成令牌就等于没开这个接口） |
| IP 白名单 | 设置键 `admin_api_allowed_cidrs`；留空回退 `127.0.0.0/8,::1/128,10.0.0.0/8,172.16.0.0/12,192.168.0.0/16`；裸 IP 自动补 `/32`、`/128` |
| 401 响应头 | `WWW-Authenticate: Bearer realm="Cncp Admin API"` |

**响应封套**（`SetEscapeHTML(false)`，中文与 `<` `>` 不转义）：

```json
{ "ok": true, "data": { } }
```

```json
{ "ok": false, "error": { "code": "not_found", "message": "账号不存在。" } }
```

固定头：`Content-Type: application/json; charset=utf-8`、`Cache-Control: no-store`、
`X-Content-Type-Options: nosniff`。

**错误码**

| HTTP | code | message |
|---|---|---|
| 500 | `internal` | `服务器内部错误。` |
| 403 | `ip_not_allowed` | `这个地址不在允许访问管理端 API 的网段内。要放开请设置 admin_api_allowed_cidrs。` |
| 401 | `unauthorized` | `管理端 API 令牌无效。` |
| 413 | `payload_too_large` | `请求体太大了。` |
| 400 | `invalid_json` | `请求体必须是 JSON 对象。` |
| 405 | `method_not_allowed` | `这个接口不支持该请求方法。` |
| 422 | `confirm_required` | `删除账号不可撤销，需要 body 里带 confirm=true。` |
| 422 | `confirm_required` | `这会把全站所有账号的已用流量清零，需要 body 里带 confirm=true。` |

**请求体**上限 8 MiB；空 body 当作 `{}`，不会报 `invalid_json`。

**分页**：`page`（默认 1）、`page_size`（默认 50，上限 500）；响应回显
`total` / `page` / `page_size`。

**时间**接受 Unix 秒、RFC3339、`2006-01-02 15:04:05`、`2006-01-02`（按当天 23:59:59 算）。

### 元信息

| 方法 | 路径 | 说明 |
|---|---|---|
| GET | `/admin-api/v1` | 自描述：`name`、`version`、`base_url`、`resources`、`auth`、`allowed` |
| GET | `/admin-api/v1/ping` | 探活：`pong: true`、`server_time`、`prefix` |

### 概览与统计

| 方法 | 路径 | 参数 | 返回 |
|---|---|---|---|
| GET | `/overview` | — | `server_time`、`today`、`counts`、`online.devices`、`traffic.*`、`payments.*` |
| GET | `/stats` | `days`（默认 14，上限 400） | `registrations[]`、`traffic[]`、`connections[]`、`online_peaks[]`、`top_nodes[]` |
| GET | `/online` | `minutes`（默认 5） | `window_minutes`、`total`、`devices[]` |

### 账号

`{id}` 可以是 account_id、邮箱或 QQ 号。

| 方法 | 路径 | 说明 |
|---|---|---|
| GET | `/accounts` | 列表；参数 `status`、`search`、`sort`、`asc`、`page`、`page_size` |
| GET | `/accounts/{id}` | 详情：账号对象 + `banned`、`ban_permanent`、`ban_until`、`ban_reason`、`grants[]`、`devices[]` |
| PATCH | `/accounts/{id}` | 改 `status`（`active`/`pending`/`disabled`）或 `log_enabled` |
| POST | `/accounts/{id}/status` | 只改状态；置 `disabled` 会撤销该账号全部会话 |
| POST | `/accounts/{id}/ban` | 限期封禁；body `hours` 或 `until_at`，加 `reason` |
| POST | `/accounts/{id}/ban-permanent` | 永久封禁；`reason` 必填，不超过 300 字 |
| POST | `/accounts/{id}/unban` | 解除封禁，状态回 `active` |
| POST | `/accounts/{id}/password` | 设口令（空则生成 16 位），返回 `password`、`generated`、`sessions_revoked` |
| DELETE | `/accounts/{id}` | 删除；body 必须 `{"confirm": true}` |
| POST | `/accounts/{id}/log` | 日志落盘开关，body `enabled` |
| POST | `/accounts/{id}/log-request` | 请求客户端上传日志；没开落盘回 `409` |
| GET | `/accounts/{id}/client-logs` | 日志清单 |
| GET | `/accounts/{id}/client-logs/{device}` | 单份内容 |
| GET | `/accounts/{id}/client-logs/{device}/download` | 下载原始文本（**不是 JSON**） |
| DELETE | `/accounts/{id}/client-logs/{device}` | 删除 |
| GET | `/accounts/{id}/grants` | 套餐记录列表；`include_revoked=1` 含已撤销 |
| POST | `/accounts/{id}/grants` | 发放套餐，`201` |
| GET | `/accounts/{id}/grants/{grant}` | 单条 |
| PATCH | `/accounts/{id}/grants/{grant}` | 修改（含 `reset_mode`、`traffic_reset_at`、`reset_traffic_now`） |
| DELETE | `/accounts/{id}/grants/{grant}` | 撤销 |
| POST | `/accounts/{id}/reset-traffic` | 重置某条套餐的流量，body `grant_id` |
| POST | `/accounts/{id}/reset-traffic-all` | 重置该账号全部流量 |
| POST | `/accounts/reset-all-traffic` | 全站清零；body 必须 `{"confirm": true}` |

账号对象字段：`account_id`、`email`、`qq`、`name`、`status`、`password_set`、
`log_enabled`、`log_request_at`、`registered_ip`、`created_at`、`updated_at`、
`last_login_at`、`review_note`、`reviewed_at`。

套餐记录对象字段：`grant_id`、`account_id`、`plan_id`、`plan_name`、`title`、
`service_status`、`from_template`、`device_limit`、`traffic_limit_bytes`、
`traffic_limit_gb`、`used_bytes`、`used_gb`、`remaining_bytes`、`remaining_gb`、
`unlimited_traffic`、`expires_at`、`expires_at_text`、`expired`、`traffic_reset_at`、
`traffic_reset_text`、`reset_mode`、`reset_day`、`reset_interval_days`、
`rewrite_profile_id`、`node_filter_id`、`upstream_id`、`created_at`、`revoked_at`、
`revoked`。

### 设备

| 方法 | 路径 | 说明 |
|---|---|---|
| GET | `/devices` | 列表；`account_id`、`status`、`sort`、`asc`、`page`、`page_size` |
| GET | `/devices/{id}` | 详情 |
| POST | `/devices/{id}/action` | body `action` ∈ `activate`/`active`、`block`/`blocked`、`block-permanent`（要 `reason`）、`remove` |
| DELETE | `/devices/{id}` | 删除 |

设备对象字段：`device_id`、`account_id`、`key_id`、`name`、`platform`、`status`、
`created_at`、`last_seen_at`、`last_seen_ip`、`activated_at`、`blocked_at`、
`block_reason`、`public_key`。

### 套餐模板

| 方法 | 路径 | 说明 |
|---|---|---|
| GET | `/plans` | 列表 |
| POST | `/plans` | 新建，`201` |
| GET | `/plans/{id}` | 详情（`{id}` 可为 id 或 name） |
| PATCH | `/plans/{id}` | 修改，并把改动同步到在用记录（返回 `synced_grants`、`sync_summary`） |
| DELETE | `/plans/{id}` | 删除；还有账号在用时回 `409` |
| GET | `/plans/{id}/nodes` | 模板可用节点 |

可写字段：`name`、`title`、`service_status`、`duration_days`、`device_limit`、
`traffic_limit_bytes`、`traffic_limit_gb`、`price_cents`、`listed`、`sort_order`、
`rewrite_profile_id`、`node_filter_id`、`reset_mode`、`reset_day`、
`reset_interval_days`、`allowed_nodes`、`blocked_nodes`。

校验文案：`服务状态只能是 normal / maintenance / disabled。`、
`有效天数必须在 0 到 36500 之间。`、`设备上限必须在 0 到 10000 之间。`、
`流量额度不能是负数。`、`重置规则只能是 none / daily / monthly / interval。`、
`每月重置日期必须 1 到 28 号（29-31 号在二月不存在）。`、
`重置间隔必须是 0 到 3650 天。`

### 上游

| 方法 | 路径 | 说明 |
|---|---|---|
| GET | `/upstreams` | 列表 |
| POST | `/upstreams` | 新建，`201`；`user_agent` 默认 `clash-verge/v2.0.3` |
| GET | `/upstreams/{id}` | 详情 |
| PATCH | `/upstreams/{id}` | 修改；`url` 留空表示不改 |
| DELETE | `/upstreams/{id}` | 删除；被引用时回 `409` 并说明引用数 |
| GET | `/upstreams/{id}/nodes` | 实时拉取节点（走缓存） |
| POST | `/upstreams/{id}/status` | 连通性测试 |

上游对象字段：`id`、`name`、`url`、`user_agent`、`note`、`enabled`、
`service_status`、`created_at`、`updated_at`。地址解密失败时 `url` 为空并附
`url_error: "地址无法解密（master.key 可能已更换）"`。

### 公开订阅链接

| 方法 | 路径 | 说明 |
|---|---|---|
| GET | `/links` | 列表 |
| POST | `/links` | 新建，`201` |
| GET | `/links/{id}` | 详情 |
| PATCH | `/links/{id}` | 修改 |
| DELETE | `/links/{id}` | 删除 |
| POST | `/links/{id}/toggle` | 启停；不给 `enabled` 就取反 |

链接对象字段：`id`、`slug`、`title`、`enabled`、`service_status`、`device_limit`、
`traffic_limit_bytes`、`traffic_limit_gb`、`expires_at`、`expires_at_text`、
`owner_account_id`、`upstream_id`、`rewrite_profile_id`、`access_password_set`、
`setup_pending`、`setup_expires_at`、`public_url`（即 `/s/<slug>`）、`created_at`、
`updated_at`。

### 节点筛选模板与节点目录

| 方法 | 路径 | 说明 |
|---|---|---|
| GET | `/node-filters` | 列表 |
| POST | `/node-filters` | 新建，`201`；body 含 `name`、`note`、`enabled`、`rules[]` |
| GET | `/node-filters/{id}` | 详情（含规则与 `used_by_plans`） |
| PUT | `/node-filters/{id}` | 全量更新（`rules` 整组替换） |
| DELETE | `/node-filters/{id}` | 删除；被套餐引用时回 `409` |
| POST | `/node-filters/{id}/toggle` | 启停 |
| GET | `/node-catalog` | 每条上游的节点集（首项是 `id=0` 的「所有上游（并集）」） |

规则对象：`id`、`filter_id`、`upstream_id`（`0` = 所有上游）、`mode`
（`allow`/`block`）、`nodes[]`、`node_count`、`sort_order`。

`upstream_id` 专属规则**覆盖**通用规则 —— 这就是「按不同上游分别筛选」的实现方式。

### 改写档案

| 方法 | 路径 | 说明 |
|---|---|---|
| GET | `/rewrite-profiles` | 列表 |
| POST | `/rewrite-profiles` | 新建，`201` |
| GET | `/rewrite-profiles/{id}` | 详情（含 `used_by_plans`、`used_by_links`） |
| PUT | `/rewrite-profiles/{id}` | 全量更新 |
| DELETE | `/rewrite-profiles/{id}` | 删除；被引用时回 `409` |
| POST | `/rewrite-profiles/preview` | 试跑改写，不写库；返回 `before[]`、`after[]`、`before_total`、`after_total` |

档案对象字段：`id`、`name`、`note`、`node_sources[]`、`group_renames`、
`deleted_groups[]`、`excluded_proxies[]`、`node_name_rules`、`node_name_prefix`、
`node_name_suffix`、`server_rewrites`、`rewrite_sni`、`show_traffic_node`、
`show_expire_node`、`user_agent`、`created_at`、`updated_at`。

### 设置与发布

| 方法 | 路径 | 说明 |
|---|---|---|
| GET | `/settings` | 设置清单（按 key 排序）；`secret` 项默认脱敏成 `****`，`reveal=1` 看明文 |
| PATCH | `/settings` | 批量写，body `{"settings": {"<key>": <value>}}`；只能改可编辑键 |
| POST | `/settings/test-mail` | SMTP 连通性测试；body `to`，可选 `subject`、`text` |
| GET | `/release` | 客户端版本与下载地址 |
| PATCH | `/release` | 改版本设置，只改出现的键 |
| GET | `/speedtest` | 测速状态与最近一轮排行；`limit` 默认 50 |

`PATCH /release` 可改：`latest_client_version`、`android_latest_client_version`、
`android_min_client_version`、`force_client_update`、`client_title`。

### 支付、审计与上报

| 方法 | 路径 | 说明 |
|---|---|---|
| GET | `/payments` | 支付订单；`limit` 默认 100、上限 1000；返回 `paid_count`、`paid_cents`、`paid_yuan` |
| GET | `/audit` | 审计日志；`limit` 同上 |
| GET | `/reports` | 上报汇总；带 `account` 参数时改成列该账号的明细 |

订单对象字段：`id`、`order_no`、`trade_no`、`account_id`、`plan_id`、`plan_name`、
`duration_days`、`amount_cents`、`amount_yuan`、`status`、`grant_id`、`note`、
`created_at`、`paid_at`。

审计条目字段：`actor`、`action`、`target`、`detail`、`ip`、`created_at`、
`created_at_text`。

### 示例

```bash
# 探活
curl -sS "{{.BaseURL}}/admin-api/v1/ping" -H "Authorization: Bearer <ADMIN_TOKEN>"

# 账号列表
curl -sS "{{.BaseURL}}/admin-api/v1/accounts?status=active&page=1&page_size=20" \
  -H "Authorization: Bearer <ADMIN_TOKEN>"

# 新建套餐模板
curl -sS -X POST "{{.BaseURL}}/admin-api/v1/plans" \
  -H "Authorization: Bearer <ADMIN_TOKEN>" -H "Content-Type: application/json" \
  -d '{"name":"monthly-100g","title":"月付 100G","duration_days":30,"device_limit":3,"traffic_limit_gb":100,"price_cents":1500,"reset_mode":"monthly","reset_day":1}'

# 给账号发套餐
curl -sS -X POST "{{.BaseURL}}/admin-api/v1/accounts/A1001/grants" \
  -H "Authorization: Bearer <ADMIN_TOKEN>" -H "Content-Type: application/json" \
  -d '{"plan":"monthly-100g","duration_days":30}'

# 永久封禁
curl -sS -X POST "{{.BaseURL}}/admin-api/v1/accounts/A1001/ban-permanent" \
  -H "Authorization: Bearer <ADMIN_TOKEN>" -H "Content-Type: application/json" \
  -d '{"reason":"共享账号对外转卖"}'
```

```json
{"ok":true,"data":{"total":1,"page":1,"page_size":20,"accounts":[{"account_id":"A1001","email":"a@example.com","qq":"10001","status":"active","used_bytes":1073741824,"used_gb":1,"limit_bytes":107374182400,"limit_gb":100,"remaining_gb":99,"devices":2,"plans":1}]}}
```

---

## 后台控制台 JSON admin_path/api

后台网页自己在用的接口。字段是 camelCase（与 `/admin-api/v1` 的 snake_case 不同），
鉴权用**后台登录 cookie**，写操作还要带 CSRF 头。

| 项 | 说明 |
|---|---|
| 基址 | `{{.BaseURL}}/admin_path/api` —— `admin_path` 是后台路径，没配后台就没有这一组 |
| Cookie | `cncp_admin`（`HttpOnly`、`SameSite=Lax`，站点是 https 时带 `Secure`） |
| CSRF | 写操作要带 `X-CSRF-Token`，值取自 `GET session` 的 `csrfToken` |
| 未登录 | `401` `{"ok":false,"error":{"code":"unauthorized","message":"登录已过期，请重新登录。"}}` |
| CSRF 失败 | `403` `{"code":"csrf","message":"会话已失效，请刷新页面。"}` |
| 登录限速 | 同一 IP 15 分钟内失败 5 次后 `429` `登录失败次数过多，请 15 分钟后再试。` |

| 方法 | 路径 | 说明 |
|---|---|---|
| GET | `/session` | 探活；未登录也回 `200`，`authenticated:false` |
| POST | `/login` | JSON 登录；成功下发 cookie 并返回 `csrfToken` |
| POST | `/logout` | 注销（要 CSRF） |
| GET | `/overview` | 仪表盘数字 + 最近 8 条审计 |
| GET | `/stats` | 统计页（含服务端生成的 SVG 图字符串）+ 账号用量表 |
| GET | `/online` | 在线设备（5 分钟窗口） |
| GET | `/audit` | 审计日志（固定最近 100 条） |
| GET | `/accounts` | 账号列表；`status`、`q`、`sort`、`order=asc` |
| GET | `/accounts/{id}` | 账号详情（含套餐与设备） |
| POST | `/accounts/{id}/status` | 改状态（`active`/`pending`/`disabled`） |
| POST | `/accounts/{id}/ban` | 限时封禁；body `hours`（1–720）+ `reason` |
| GET | `/devices` | 设备列表；`account`、`status`、`sort`、`order` |
| POST | `/devices/{id}/status` | `active` / `blocked`（封禁顺带撤会话） |
| POST | `/devices/{id}/remove` | 移除设备 |
| GET | `/reports` | 上报汇总；`q` 过滤 |
| GET | `/reports/{account}` | 单账号上报明细（最近 200 条） |
| GET | `/plans` | 套餐模板列表（只读） |
| GET | `/upstreams` | 上游列表（只读） |
| GET | `/links` | 订阅链接列表（只读，含完整 URL 与用量） |
| POST | `/upstreams/{id}/status` | 启停上游；body `enabled` |
| POST | `/links/{id}/status` | 启停链接；不给 `enabled` 就取反 |
| GET | `/settings` | 设置页完整结构（分组；密钥项只回 `isSet`） |
| POST | `/settings` | 保存设置；`values` 只处理出现的键，`clears` 显式清空，密钥项留空 = 不改 |
| GET | `/release` | 发布页字段 |
| POST | `/release` | 保存发布设置 |
| GET | `/speedtest` | 测速页（计划 + 最近一轮榜单 + 客户端会选的节点） |

> 这一组**没有增删套餐 / 上游 / 链接**的能力 —— 那些走 `/admin-api/v1`。
> 后台网页的增删改是表单 POST，不是这里的 JSON 接口。

### 示例

```bash
# 登录（拿 cookie 与 csrfToken）
curl -sS -c cookie.txt -X POST "{{.BaseURL}}/admin_path/api/login" \
  -H "Content-Type: application/json" \
  -d '{"username":"<USERNAME>","password":"<PASSWORD>"}'

# 只读
curl -sS -b cookie.txt "{{.BaseURL}}/admin_path/api/accounts?status=active&q=10001"

# 写操作要带 csrf
curl -sS -b cookie.txt -X POST "{{.BaseURL}}/admin_path/api/accounts/A1001/status" \
  -H "X-CSRF-Token: <CSRF_TOKEN>" -H "Content-Type: application/json" \
  -d '{"status":"disabled"}'
```

```json
{"ok":true,"data":{"username":"admin","csrfToken":"4f2c9a..."}}
```

---

## 附录：速查

| 接口组 | 前缀 | 鉴权 | 封套 |
|---|---|---|---|
| 客户端协议 | `/api/v1` | 客户端会话（除公开端点） | `{"ok":…,"data":…}` |
| 公开订阅 | `/s/{slug}` | 链接本身 | 纯文本 / YAML |
| 支付回调 | `/pay` | IP 白名单 + Bearer（notify 用签名） | 封套 / 纯文本 |
| 管理端 API | `/admin-api/v1` | `adm_` 令牌 + IP 白名单 | 封套 |
| 后台控制台 | `/admin_path/api` | 登录会话 + CSRF | `{"ok":…,"data":…}` |

| 我该用哪个 | 场景 |
|---|---|
| `/api/v1` | 写客户端、做第三方登录接入 |
| `/s/{slug}` | 只要一条能直接导入 Clash 的订阅链接 |
| `/pay` | 发卡网、收银台自动发货 |
| `/admin-api/v1` | 外部运维面板、定时任务、批量改账号 |
| `/admin_path/api` | 只是想让后台网页自动化（一般用不到，登录态难维护） |

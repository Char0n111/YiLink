-- cncp-server 新库 schema（SQLite）
--
-- ===========================================================================
-- 为什么要从「文档存储」换成真正的表
-- ===========================================================================
-- 现有 PHP 面板把所有数据存成 `app_documents(name, data)`：集合名 → 一坨 JSON。
-- 这个设计带来过几类**已经真实发生过**的问题：
--
--   1. **并发丢更新**：两个请求同时「读-改-写」同一个文档，后写的覆盖先写的。
--      修法是整个集合加文件锁 —— 但那等于把所有写串行化。
--   2. **没有不变式**：「同一个 QQ 只能绑一个账号」「deviceId 全局唯一」
--      「会话必须属于某个账号」这类规则只能靠**每次调用都记得检查**。
--      漏一次就是数据损坏，而且损坏之后没有任何东西会报错。
--   3. **没有迁移能力**：加一个字段要写兼容代码读旧记录，永远删不掉旧分支。
--      现有数据里同时存在 `passwordHash` 与 `legacyPasswordHash` 就是这个后果。
--   4. **集合形状不一致**：实测发现 subscriptions/plans/upstreams 是**数组**，
--      accounts/devices 是**对象**，sequences 是标量映射 —— 全靠调用方自己判断。
--
-- 换成表之后：唯一约束由数据库保证、事务由数据库保证、字段类型由数据库保证，
-- 迁移有版本号可循。这一节的所有决定都服务于「让错误不可能发生」而不是
-- 「让代码写得快」。
--
-- ===========================================================================
-- 三条贯穿全表的设计约定
-- ===========================================================================
--   A. **时间统一用 INTEGER Unix 秒**（UTC）。
--      现有数据里时间有三种写法：ISO8601 字符串（"2026-09-18T14:37:28+00:00"）、
--      Unix 秒（client_sessions.createdAt）、以及 `gmdate('c')` 与 `time()` 混用。
--      字符串比较看似能用，但一旦出现带/不带时区偏移的混写就会排错序 ——
--      「最久未使用的设备」这类判断直接依赖时间排序，排错就会顶错设备。
--      整数秒没有这个问题，且 SQLite 里可以直接比较、索引。
--
--   B. **敏感字段以 `_enc` 结尾**，内容是 AES-256-GCM 密文。
--      命名上就标出来，避免有人 SELECT * 之后顺手把密文当明文用，
--      也避免新增字段时忘记加密。
--
--   C. **枚举用 TEXT + CHECK 约束**，不用整数。
--      整数枚举省不了多少空间，但排查线上数据时要对着代码翻译，
--      而且插错一个数字数据库不会拦。CHECK 约束能把拼写错误变成写入失败。

PRAGMA journal_mode = WAL;
PRAGMA foreign_keys = ON;
PRAGMA busy_timeout = 10000;

-- ===========================================================================
-- schema 版本
-- ===========================================================================
-- 不用 SQLite 的 user_version，因为迁移工具需要记录「什么时候、从哪迁来的」，
-- 而不只是一个数字。这张表同时是迁移的可审计记录。
CREATE TABLE IF NOT EXISTS schema_migrations (
    version     INTEGER PRIMARY KEY,
    applied_at  INTEGER NOT NULL,
    note        TEXT    NOT NULL DEFAULT ''
);

-- ===========================================================================
-- 站点配置（替代 config.json）
-- ===========================================================================
-- 现有 config.json 是一个混装的文件：既有安装信息（installed_at、base_url）、
-- 又有密钥（app_key、admin_password_hash）、又有业务配置（security_notice、
-- contact_qq、registration_enabled）。它被整个读进内存、整个写回 ——
-- 于是「改一条安全公告」和「轮换加密密钥」走的是同一条路径，风险等级却差了几个数量级。
--
-- 拆成键值表之后，密钥类字段可以单独限制权限、单独备份、单独轮换。
CREATE TABLE IF NOT EXISTS settings (
    key         TEXT PRIMARY KEY,
    value       TEXT NOT NULL DEFAULT '',
    -- secret=需要保护（日志/导出里要打码）；public=可以出现在客户端 meta 里
    visibility  TEXT NOT NULL DEFAULT 'public'
                CHECK (visibility IN ('public', 'secret', 'internal')),
    updated_at  INTEGER NOT NULL
);

-- ===========================================================================
-- 管理员
-- ===========================================================================
-- 现有实现只有一个管理员，账号密码写在 config.json 里。
-- 独立成表是为了支持「多个管理员」与「审计谁做了什么」，
-- 同时让管理员的密码哈希与用户的走同一套校验路径（少一条只在后台生效的分支）。
CREATE TABLE IF NOT EXISTS admins (
    id              INTEGER PRIMARY KEY AUTOINCREMENT,
    username        TEXT NOT NULL UNIQUE,
    password_hash   TEXT NOT NULL,
    -- 登录成功时如果发现哈希参数过时（如 cost 偏低），用它标记需要重算
    needs_rehash    INTEGER NOT NULL DEFAULT 0,
    created_at      INTEGER NOT NULL,
    last_login_at   INTEGER,
    last_login_ip   TEXT NOT NULL DEFAULT ''
);

-- ===========================================================================
-- 上游订阅源
-- ===========================================================================
CREATE TABLE IF NOT EXISTS upstreams (
    id              INTEGER PRIMARY KEY AUTOINCREMENT,
    name            TEXT NOT NULL,
    -- 上游地址必须加密：它通常带有 token，泄露等于别人可以白用你的上游。
    -- 现有实现也是加密的（legacycrypto 的 v1: 格式），迁移时解密后重新加密。
    url_enc          TEXT NOT NULL,
    user_agent      TEXT NOT NULL DEFAULT '',
    note            TEXT NOT NULL DEFAULT '',
    enabled         INTEGER NOT NULL DEFAULT 1 CHECK (enabled IN (0, 1)),
    service_status  TEXT NOT NULL DEFAULT 'normal'
                    CHECK (service_status IN ('normal', 'maintenance', 'stopped')),
    -- 节点级覆盖（改名字/改地址等），JSON 数组。
    -- 用 JSON 而不是子表：它是**整块读写**的配置，从不按元素查询，
    -- 拆表只会带来 join 成本和「部分更新」的一致性麻烦。
    node_overrides  TEXT NOT NULL DEFAULT '[]',
    created_at      INTEGER NOT NULL,
    updated_at      INTEGER NOT NULL
);

-- ===========================================================================
-- 节点改写档案
-- ===========================================================================
-- ⚠️ 这是相对现有实现最重要的一处结构调整。
--
-- 现有 `plans` 与 `subscriptions` 两张表**各自重复了 18 个同样的字段**：
--   node_sources, group_renames, node_name_rules, node_name_prefix,
--   node_name_suffix, server_rewrites, excluded_proxies, deleted_groups,
--   rewrite_sni, show_traffic_node, show_expire_node, user_agent ...
--
-- 这不只是"看着冗余"。它意味着：
--   - 「过滤规则有个 bug」要改两个地方，漏一个就出现"套餐生效了但订阅没生效"
--   - 迁移/校验代码也要写两遍，两遍迟早不一致
--   - 想给用户看一眼"你的节点是怎么被改写的"时，得先判断该读哪一份
--
-- 抽成档案表之后，套餐与订阅都只存一个 profile_id。多个套餐可以共用同一份
-- 改写规则 —— 这才是运营时真实想要的行为（"这几个套餐的节点处理方式一样"）。
CREATE TABLE IF NOT EXISTS rewrite_profiles (
    id                  INTEGER PRIMARY KEY AUTOINCREMENT,
    name                TEXT NOT NULL UNIQUE,
    note                TEXT NOT NULL DEFAULT '',

    -- 节点来源过滤：JSON 数组，元素形如
    --   {"upstreamId": 1, "groups": ["良心云"], "exclude": false}
    node_sources        TEXT NOT NULL DEFAULT '[]',
    -- 分组重命名：JSON 对象 {"原组名": "新组名"}
    group_renames       TEXT NOT NULL DEFAULT '{}',
    -- 被删掉的分组：JSON 数组
    deleted_groups      TEXT NOT NULL DEFAULT '[]',
    -- 按名字排除的节点：JSON 数组（支持通配）
    excluded_proxies    TEXT NOT NULL DEFAULT '[]',
    -- 节点改名规则：JSON 数组
    node_name_rules     TEXT NOT NULL DEFAULT '[]',
    node_name_prefix    TEXT NOT NULL DEFAULT '',
    node_name_suffix    TEXT NOT NULL DEFAULT '',
    -- 服务端地址改写（换 SNI / 换域名）：JSON 数组
    server_rewrites     TEXT NOT NULL DEFAULT '[]',
    rewrite_sni         INTEGER NOT NULL DEFAULT 0 CHECK (rewrite_sni IN (0, 1)),
    -- 是否在配置里注入"剩余流量""套餐到期"两个信息节点
    show_traffic_node   INTEGER NOT NULL DEFAULT 1 CHECK (show_traffic_node IN (0, 1)),
    show_expire_node    INTEGER NOT NULL DEFAULT 1 CHECK (show_expire_node IN (0, 1)),
    -- 拉上游时用的 UA。有些上游按 UA 返回不同格式。
    user_agent          TEXT NOT NULL DEFAULT '',

    created_at          INTEGER NOT NULL,
    updated_at          INTEGER NOT NULL
);

-- ===========================================================================
-- 套餐模板
-- ===========================================================================
CREATE TABLE IF NOT EXISTS plans (
    id                  INTEGER PRIMARY KEY AUTOINCREMENT,
    name                TEXT NOT NULL UNIQUE,   -- 机器可读的短名，如 standard
    title               TEXT NOT NULL,          -- 给用户看的名字
    service_status      TEXT NOT NULL DEFAULT 'normal'
                        CHECK (service_status IN ('normal', 'maintenance', 'stopped')),
    duration_days       INTEGER NOT NULL DEFAULT 30,
    -- 0 表示不限
    device_limit        INTEGER NOT NULL DEFAULT 1 CHECK (device_limit >= 0),
    traffic_limit_bytes INTEGER NOT NULL DEFAULT 0 CHECK (traffic_limit_bytes >= 0),
    -- 套餐目录（客户端「套餐」页）。契约见 docs/套餐页-服务端套餐目录.md。
    --   price_cents  价格（**分**）。0 = 不标价，客户端显示「联系客服询价」
    --   listed       是否上架到客户端；默认 0 = 后台建了但客户端看不到
    --   sort_order   排序，小的在前；相同按 id 升序
    -- 价格用整数分而不是 float64：元为单位的浮点数在 "9.9 * 100" 这类换算上
    -- 会出现 989.9999…，取整后变成 989 分 = ¥9.89，价签与站长填的不是同一个数。
    price_cents         INTEGER NOT NULL DEFAULT 0 CHECK (price_cents >= 0),
    listed              INTEGER NOT NULL DEFAULT 0 CHECK (listed IN (0, 1)),
    sort_order          INTEGER NOT NULL DEFAULT 0,
    rewrite_profile_id  INTEGER REFERENCES rewrite_profiles(id) ON DELETE SET NULL,
    -- 流量自动重置规则（三种模式，见 store.NextResetAt）。
    --   none      不自动重置
    --   daily     每天 00:00 清空
    --   monthly   每月第 reset_day 天 00:00 清空（1..28）
    --   interval  每 reset_interval_days 天清空一次
    -- 为什么 monthly 只到 28：29/30/31 在二月不存在，按日顺延会漂成
    -- 「每月 3 号」，站长设了 31 号却在 3 号看到流量归零，比不支持更糟。
    reset_mode          TEXT NOT NULL DEFAULT 'none'
                        CHECK (reset_mode IN ('none', 'daily', 'monthly', 'interval')),
    reset_day           INTEGER NOT NULL DEFAULT 0
                        CHECK (reset_day >= 0 AND reset_day <= 28),
    reset_interval_days INTEGER NOT NULL DEFAULT 0
                        CHECK (reset_interval_days >= 0),
    -- 引用一份「节点筛选模板」（见文件末尾 node_filters）。
    --
    -- 与 allowed_nodes / blocked_nodes 的关系：那两列是**这个套餐自己**的名单，
    -- 而筛选模板是**按上游分别**存规则的东西 —— 同一个模板可以在上游 A 上
    -- 只留香港节点、在上游 B 上只留日本节点。生成配置时会先套模板里
    -- 与该上游匹配的那一组，再套这两列。
    node_filter_id      INTEGER REFERENCES node_filters(id) ON DELETE SET NULL,
    -- 套餐级节点黑白名单（多行文本，一行一个节点名，支持通配符）。
    -- 白名单非空 = 该套餐只出现这些节点；黑名单 = 这些节点移除。
    allowed_nodes       TEXT NOT NULL DEFAULT '',
    blocked_nodes       TEXT NOT NULL DEFAULT '',
    -- 套餐附带的 API 配额（0 = 不带 API）。见 api_keys 那一节的说明。
    --
    -- 放在套餐上而不是"发套餐时站长手动再发一次 Key"：套餐本来就是
    -- "买了就有这些权益"的打包，API 次数属于权益的一部分 —— 让站长
    -- 每发一次套餐还要记得手动补一把 Key，迟早会漏（漏了用户来问，
    -- 站长还要回头查"当时发没发"）。
    api_quota_mode   TEXT NOT NULL DEFAULT 'total'
                     CHECK (api_quota_mode IN ('total', 'period')),
    api_quota_period TEXT NOT NULL DEFAULT 'month'
                     CHECK (api_quota_period IN ('day', 'week', 'month', 'quarter', 'year')),
    api_quota_limit  INTEGER NOT NULL DEFAULT 0 CHECK (api_quota_limit >= 0),
    -- 这个套餐**允不允许**用开发者 API（0 = 不允许，1 = 允许）。
    --
    -- 与 api_quota_limit 是两件事，不能互相替代：
    --   api_enabled      = 这档套餐的用户**有没有资格**调 API；
    --   api_quota_limit  = 随套餐发的那把 Key 有多少次额度。
    -- 站长要能明确关掉某一档的 API 资格 —— 典型的是注册赠送的免费套餐：
    -- 注册即得，不该顺带白拿 API。默认 0（不允许），要开必须显式勾。
    api_enabled      INTEGER NOT NULL DEFAULT 0 CHECK (api_enabled IN (0, 1)),
    created_at          INTEGER NOT NULL,
    updated_at          INTEGER NOT NULL
);

-- ===========================================================================
-- 账号
-- ===========================================================================
-- 账号标识（account_id）可以是邮箱，也可以是历史遗留的 5-12 位纯数字 QQ。
-- 保留数字形态是**为了兼容**：现有 2 个账号就是纯数字，它们的客户端
-- （如果还在用）会拿数字当账号名登录。新注册一律走邮箱。
CREATE TABLE IF NOT EXISTS accounts (
    account_id      TEXT PRIMARY KEY,
    email           TEXT NOT NULL UNIQUE,
    -- QQ 不是必填（历史账号可能没有），但一旦填了就必须全局唯一 ——
    -- 这条规则以前只写在应用代码里，现在由 UNIQUE 索引保证。
    qq              TEXT UNIQUE,
    name            TEXT NOT NULL DEFAULT '',
    password_hash   TEXT NOT NULL,
    status          TEXT NOT NULL DEFAULT 'pending'
                    CHECK (status IN ('pending', 'active', 'disabled')),
    registered_ip   TEXT NOT NULL DEFAULT '',
    review_note     TEXT NOT NULL DEFAULT '',
    reviewed_at     INTEGER,
    -- 风控：临时封禁的解封时间与原因（0 = 不是临时封禁）。
    -- 语义见文件末尾「风控」那一节：banned 不单独占一个 status 取值。
    ban_until       INTEGER NOT NULL DEFAULT 0,
    ban_reason      TEXT NOT NULL DEFAULT '',
    -- 是否允许这个账号的客户端把诊断日志落盘（站长在后台按需开，默认关）。
    --
    -- 为什么放在**账号**上而不是设备上：站长要的是"我说谁能写日志，谁才能写"。
    -- 设备状态（pending/active）描述的是"这台设备登录过没有"，不是授权 ——
    -- 见 adminpanel/templates/devices.html 里那段说明。
    log_enabled     INTEGER NOT NULL DEFAULT 0,
    -- 站长点过「请求上传日志」的时间（0 = 没有待处理的请求）。
    --
    -- 做成"请求 → 客户端下次同步时上传"，而不是"客户端定时上传"：
    -- 日志是排查某个具体问题时才要的东西，定时上传等于一直在传几百 KB 的
    -- 无用数据（用户的流量、服务端的存储都是白花）。站长点一下，最多 15 秒后
    -- 客户端就会把日志传上来，之后这个字段清零（见 cncp.Service.SaveClientLog）。
    log_request_at  INTEGER NOT NULL DEFAULT 0,
    created_at      INTEGER NOT NULL,
    updated_at      INTEGER NOT NULL,
    last_login_at   INTEGER
);

CREATE INDEX IF NOT EXISTS idx_accounts_qq ON accounts(qq) WHERE qq IS NOT NULL;

-- ===========================================================================
-- 账号已分配的套餐（快照）
-- ===========================================================================
-- 关键设计：这是**快照**，不是对 plans 的引用。
-- 站长改套餐模板不该让已分配的用户掉线或流量突变 —— 那个坑很隐蔽：
-- 用户半夜被改配置断线，而站长只是"把流量从 100G 调到 200G"。
-- 要改已分配的用户，必须显式地重新分配。
CREATE TABLE IF NOT EXISTS account_plans (
    id                  INTEGER PRIMARY KEY AUTOINCREMENT,
    account_id          TEXT NOT NULL REFERENCES accounts(account_id) ON DELETE CASCADE,
    -- grant_id 是客户端协议里当 planId 用的那个字符串（`g_` 前缀）。
    -- 它必须唯一：客户端会拿它来指定要哪个套餐，重复的话服务端无法判断该给哪一份。
    grant_id            TEXT NOT NULL UNIQUE,
    plan_id             INTEGER REFERENCES plans(id) ON DELETE SET NULL,
    title               TEXT NOT NULL,
    plan_name           TEXT NOT NULL DEFAULT '',
    service_status      TEXT NOT NULL DEFAULT 'normal'
                        CHECK (service_status IN ('normal', 'maintenance', 'stopped')),
    expires_at          INTEGER NOT NULL,
    device_limit        INTEGER NOT NULL DEFAULT 1,
    traffic_limit_bytes INTEGER NOT NULL DEFAULT 0,
    -- 流量统计来自上游的 subscription-userinfo。这里存最近一次观测值，
    -- 用来算"是否超额"。upstream_usage 表里另存基线与历史。
    last_used_bytes     INTEGER NOT NULL DEFAULT 0,
    last_observed_at    INTEGER,
    rewrite_profile_id  INTEGER REFERENCES rewrite_profiles(id) ON DELETE SET NULL,
    -- 这一条套餐自己的节点筛选模板（覆盖套餐模板上的那一份）。
    -- 0/NULL = 跟着套餐模板走。
    node_filter_id      INTEGER REFERENCES node_filters(id) ON DELETE SET NULL,
    upstream_id         INTEGER REFERENCES upstreams(id) ON DELETE SET NULL,
    -- 本套餐自己的上游地址覆盖（极少用；为空则用 upstream_id 的）
    upstream_url_enc    TEXT NOT NULL DEFAULT '',
    -- 流量重置时间：到了这个时刻把 last_used_bytes 归零。
    -- 0 = 不重置（一次买断的套餐就是这种）。
    -- 存的是"下一次重置的时刻"，重置发生时顺延一个月 —— 而不是存"每月的哪一天"，
    -- 因为站长要的是"从今天起算一个月后清一次"，不是"每月 1 号清"。
    traffic_reset_at    INTEGER NOT NULL DEFAULT 0,
    -- 分配时从套餐模板快照下来的重置规则，重置任务靠它算下一次
    reset_mode          TEXT NOT NULL DEFAULT 'none'
                        CHECK (reset_mode IN ('none', 'daily', 'monthly', 'interval')),
    reset_day           INTEGER NOT NULL DEFAULT 0,
    reset_interval_days INTEGER NOT NULL DEFAULT 0,
    -- 撤销是**标记**而不是删除：保留记录才能回答"这个用户之前有过什么"。
    -- 现有实现也是这么做的（revokedAt），迁移时保持同样语义。
    revoked_at          INTEGER,
    created_at          INTEGER NOT NULL,
    updated_at          INTEGER NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_account_plans_account ON account_plans(account_id);

-- ===========================================================================
-- 公开订阅链接（历史功能）
-- ===========================================================================
-- 现有面板有一套 `/s/{slug}` 的公开订阅链接，按 slug 分发、可用密码保护。
-- 新架构下面向自研客户端的是 /api/v1，但**老的公开链接不能砍** ——
-- 可能已经有人把链接填进了别的客户端。所以保留为独立概念，
-- 而不是像现在这样和"账号套餐"共用一张表（那正是 18 个重复字段的来源之一）。
CREATE TABLE IF NOT EXISTS public_links (
    id                  INTEGER PRIMARY KEY AUTOINCREMENT,
    slug                TEXT NOT NULL UNIQUE,
    title               TEXT NOT NULL DEFAULT '',
    enabled             INTEGER NOT NULL DEFAULT 1 CHECK (enabled IN (0, 1)),
    service_status      TEXT NOT NULL DEFAULT 'normal'
                        CHECK (service_status IN ('normal', 'maintenance', 'stopped')),
    device_limit        INTEGER NOT NULL DEFAULT 0,
    traffic_limit_bytes INTEGER NOT NULL DEFAULT 0,
    expires_at          INTEGER,
    -- 访问密码（可选）。空字符串表示无需密码。
    access_password_hash TEXT NOT NULL DEFAULT '',
    -- 一次性设密链接（72 小时有效），对应现有 setup_token_hash/expires
    setup_token_hash    TEXT NOT NULL DEFAULT '',
    setup_token_expires INTEGER,
    -- 链接的归属账号。
    --
    -- 为什么必须有：设密链接（`/user/setup/{token}`）要回答"给**谁**设密码"。
    -- 令牌本身只证明"你有权设一次密码"，不说明设给哪个账号 ——
    -- 没有这一列就只能 404，而线上确实还有未过期的令牌在用户手里。
    --
    -- 现有 PHP 面板里这个归属叫 `owner_qq`（存的既可能是数字也可能是邮箱），
    -- 迁移时会被归一成账号 ID。
    owner_account_id    TEXT REFERENCES accounts(account_id) ON DELETE SET NULL,
    upstream_id         INTEGER REFERENCES upstreams(id) ON DELETE SET NULL,
    upstream_url_enc    TEXT NOT NULL DEFAULT '',
    rewrite_profile_id  INTEGER REFERENCES rewrite_profiles(id) ON DELETE SET NULL,
    created_at          INTEGER NOT NULL,
    updated_at          INTEGER NOT NULL
);

-- ===========================================================================
-- 设备
-- ===========================================================================
CREATE TABLE IF NOT EXISTS devices (
    device_id       TEXT PRIMARY KEY,
    account_id      TEXT REFERENCES accounts(account_id) ON DELETE CASCADE,
    key_id          TEXT NOT NULL DEFAULT '',
    -- X25519 公钥（base64）。公钥不是秘密，明文存是对的：
    -- 加密它没有意义（它本来就发给服务端），而加密后每次取配置都要解密一次。
    public_key      TEXT NOT NULL,
    name            TEXT NOT NULL DEFAULT '',
    platform        TEXT NOT NULL DEFAULT 'unknown',
    status          TEXT NOT NULL DEFAULT 'pending'
                    CHECK (status IN ('pending', 'active', 'blocked')),
    created_at      INTEGER NOT NULL,
    last_seen_at    INTEGER NOT NULL,
    last_seen_ip    TEXT NOT NULL DEFAULT '',
    -- 客户端版本：注册时记录 appVersion，之后每次心跳刷新（在线用户页展示）。
    client_version  TEXT NOT NULL DEFAULT '',
    activated_at    INTEGER,
    -- 封禁时刻与原因（0 / 空串 = 没被封过）。
    --
    -- 设备封禁没有「到期时间」这个概念：一台设备被判成刷子之后就是永久拒绝，
    -- 站长要放行得自己去点「解除封禁」。这两列存在的意义是留痕 ——
    -- 三个月后有人问「这台为什么被封」，页面能直接显示当时填的理由和日期。
    blocked_at      INTEGER NOT NULL DEFAULT 0,
    block_reason    TEXT NOT NULL DEFAULT ''
);

-- 顶替逻辑要按账号找「最久未出现的 active 设备」，这个索引直接服务那条查询。
CREATE INDEX IF NOT EXISTS idx_devices_account_status
    ON devices(account_id, status, last_seen_at);

-- ===========================================================================
-- 客户端会话
-- ===========================================================================
-- 主键是令牌的 SHA-256 **hex 字符串**（64 字符），明文令牌只出现在登录响应里。
-- 沿用现有方案是有意的：迁移时现有 40 条会话可以直接搬过来，
-- 已登录的客户端**不需要重新登录**。这一点是「用户无感切换」的关键。
CREATE TABLE IF NOT EXISTS client_sessions (
    token_hash      TEXT PRIMARY KEY,
    account_id      TEXT NOT NULL REFERENCES accounts(account_id) ON DELETE CASCADE,
    device_id       TEXT NOT NULL,
    created_at      INTEGER NOT NULL,
    expires_at      INTEGER NOT NULL,
    last_used_at    INTEGER NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_client_sessions_device ON client_sessions(device_id);
CREATE INDEX IF NOT EXISTS idx_client_sessions_account ON client_sessions(account_id);

-- ===========================================================================
-- 防重放（config 接口的 nonce）
-- ===========================================================================
-- 只在 10 分钟窗口内有意义，所以带过期时间，由后台任务清理。
-- 现有实现把它存在文档里，从不清理 —— 一个持续被调用的面板会无限增长。
CREATE TABLE IF NOT EXISTS used_nonces (
    nonce       TEXT PRIMARY KEY,
    account_id  TEXT NOT NULL DEFAULT '',
    used_at     INTEGER NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_used_nonces_used_at ON used_nonces(used_at);

-- ===========================================================================
-- 限速（登录失败、注册频率、错误上报）
-- ===========================================================================
-- 合并成一张表：三种限速的形状完全一样（一个 key → 一串发生时间），
-- 分开建三张表只会让清理逻辑写三遍。
CREATE TABLE IF NOT EXISTS rate_events (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    bucket      TEXT NOT NULL,   -- login / register / report / ...
    key         TEXT NOT NULL,   -- 如 "ip|email"
    occurred_at INTEGER NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_rate_events_lookup ON rate_events(bucket, key, occurred_at);

-- ===========================================================================
-- 上游流量基线（用于把「上游累计值」换算成「本次增量」）
-- ===========================================================================
-- 上游的 subscription-userinfo 给的是累计值，而用户换套餐/换上游后累计值会重置。
-- 没有基线就无法区分「真的用了 50G」和「计数器归零后又用了 50G」，
-- 于是要么误判超额、要么放过超额。
CREATE TABLE IF NOT EXISTS upstream_usage (
    upstream_id     INTEGER NOT NULL REFERENCES upstreams(id) ON DELETE CASCADE,
    device_id       TEXT NOT NULL DEFAULT '',
    -- 上一次观测到的上游累计值
    baseline_bytes  INTEGER NOT NULL DEFAULT 0,
    last_total_bytes INTEGER NOT NULL DEFAULT 0,
    last_used_bytes INTEGER NOT NULL DEFAULT 0,
    last_seen_at    INTEGER NOT NULL,
    PRIMARY KEY (upstream_id, device_id)
);

-- ===========================================================================
-- 公开订阅链接的用量基线
-- ===========================================================================
-- ===========================================================================
-- 为什么不能复用 upstream_usage
-- ===========================================================================
-- `upstream_usage` 的主键是 (upstream_id, device_id)，其中 upstream_id 有
-- 外键约束。而线上 4 条公开链接里有 3 条 **没有关联上游** ——
-- 它们用自己的 `upstream_url_enc`（同一家机场、不同 token 的快照地址）。
--
-- 那 3 条链接都配了 250 GB 的流量上限，但因为没有 upstream_id，
-- 就没法在 upstream_usage 里落一行基线，于是：
--
--     基线永远是"当前用量" → 已用量永远是 0 → **流量上限永远不生效**
--
-- 现有 PHP 实现的基线是按**订阅 id** 记的（`accesses` 存储），
-- 与 upstream_id 无关。所以这里也应按"链接"记，而不是按上游记。
--
-- 用一张独立的表而不是给 upstream_usage 加可空列：后者会让主键里出现
-- NULL，而 SQLite 的 UNIQUE 索引把每个 NULL 都当成不同的值 ——
-- 同一条链接能插进无数行，主键形同虚设。
CREATE TABLE IF NOT EXISTS link_usage (
    slug            TEXT PRIMARY KEY,
    -- 上一次观测到的上游累计值（整条线路共享，所以只是基线）
    baseline_bytes  INTEGER NOT NULL DEFAULT 0,
    last_total_bytes INTEGER NOT NULL DEFAULT 0,
    -- 这条链接自己的已用量 = 当前累计 - 基线
    last_used_bytes INTEGER NOT NULL DEFAULT 0,
    last_seen_at    INTEGER NOT NULL
);

-- ===========================================================================
-- 客户端错误上报（只写不读，见 PHP 侧的 REPORT_LIMIT 设计）
-- ===========================================================================
CREATE TABLE IF NOT EXISTS client_reports (
    id              INTEGER PRIMARY KEY AUTOINCREMENT,
    account_id      TEXT NOT NULL DEFAULT '',
    device_id       TEXT NOT NULL DEFAULT '',
    platform        TEXT NOT NULL DEFAULT '',
    client_version  TEXT NOT NULL DEFAULT '',
    stage           TEXT NOT NULL DEFAULT '',
    -- 服务端已做脱敏（域名/IP/端口/凭据都替换过）。见 ClientApi::scrubReport。
    message         TEXT NOT NULL DEFAULT '',
    ip              TEXT NOT NULL DEFAULT '',
    created_at      INTEGER NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_client_reports_created ON client_reports(created_at);

-- ===========================================================================
-- 浏览器会话（用户自助页）
-- ===========================================================================
-- ⚠️ 与 client_sessions **必须分开**，不能复用。
--
-- 两者的信任模型完全不同：
--   - client_sessions：令牌由原生客户端持有，放在 Authorization 头里。
--     第三方页面无法让浏览器"自动带上"它，所以天然免疫 CSRF。
--   - 本表：令牌放在 Cookie 里，浏览器**会自动带上**。
--     于是任何第三方页面都能诱导用户发起请求 —— 必须配 CSRF token。
--
-- 混用一套会有两个后果：一是客户端令牌被迫加上 CSRF 校验（原生客户端
-- 没法提供），二是浏览器会话被当成设备会话，让"浏览器登录一次"
-- 就占掉一个设备名额 —— 而那根本不是设备。
CREATE TABLE IF NOT EXISTS web_sessions (
    token_hash  TEXT PRIMARY KEY,
    account_id  TEXT NOT NULL REFERENCES accounts(account_id) ON DELETE CASCADE,
    -- CSRF token 明文存：它不是凭据，只是个"这个表单来自本站"的凭证。
    -- 加密它没有意义 —— 它本来就要回显在 HTML 里给浏览器。
    csrf_token  TEXT NOT NULL,
    created_at  INTEGER NOT NULL,
    expires_at  INTEGER NOT NULL,
    last_used_at INTEGER NOT NULL,
    ip          TEXT NOT NULL DEFAULT '',
    user_agent  TEXT NOT NULL DEFAULT ''
);

CREATE INDEX IF NOT EXISTS idx_web_sessions_account ON web_sessions(account_id);

-- ===========================================================================
-- 管理员会话（后台）
-- ===========================================================================
-- ⚠️ 与 web_sessions **分开**，不能复用。
--
-- 用户会话指向 accounts（某个客户），管理员会话指向 admins（站点所有者）。
-- 复用一张表意味着 admin_id 与 account_id 挤在同一列里，
-- 而"这一行到底是客户还是站长"要靠额外判断 —— 那种判断只要漏一处，
-- 就是一个普通用户能打开后台的越权漏洞。
--
-- 两张表让"拿用户会话去访问后台"在数据结构层面就不可能：
-- 后台的鉴权只查 admin_sessions，查到就是管理员。
CREATE TABLE IF NOT EXISTS admin_sessions (
    token_hash   TEXT PRIMARY KEY,
    admin_id     INTEGER NOT NULL REFERENCES admins(id) ON DELETE CASCADE,
    csrf_token   TEXT NOT NULL,
    created_at   INTEGER NOT NULL,
    expires_at   INTEGER NOT NULL,
    last_used_at INTEGER NOT NULL,
    ip           TEXT NOT NULL DEFAULT '',
    user_agent   TEXT NOT NULL DEFAULT ''
);

CREATE INDEX IF NOT EXISTS idx_admin_sessions_admin ON admin_sessions(admin_id);

-- ===========================================================================
-- 审计日志
-- ===========================================================================
-- 现有实现完全没有。加上它是因为新架构里"用户能自助删设备"了 ——
-- 一旦用户能自己改状态，出问题时就必须能回答"是谁、什么时候、把哪台设备怎么了"。
-- 没有审计日志，用户说"我的设备被删了"时只能靠猜。
CREATE TABLE IF NOT EXISTS audit_log (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    actor       TEXT NOT NULL,   -- admin:<id> / account:<account_id> / system
    action      TEXT NOT NULL,   -- device.remove / plan.grant / ...
    target      TEXT NOT NULL DEFAULT '',
    detail      TEXT NOT NULL DEFAULT '',
    ip          TEXT NOT NULL DEFAULT '',
    created_at  INTEGER NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_audit_log_created ON audit_log(created_at);

-- ===========================================================================
-- 邀请码
-- ===========================================================================
-- 每个账号自动拥有一个专属邀请码（注册时懒生成，见 store.EnsureInviteCode）。
--
-- 为什么是"一人一码"而不是"一码多人"：
--   要给邀请人发奖励，就必须知道"这一码是谁的"。一码多人时那个人是含糊的，
--   而且码一旦泄露就分不清是谁带来的用户。专属码天然把"谁邀请的"钉死了。
CREATE TABLE IF NOT EXISTS invite_codes (
    code             TEXT PRIMARY KEY,
    -- 一个账号只有一个码，所以 owner 上要唯一约束。
    owner_account_id TEXT NOT NULL UNIQUE REFERENCES accounts(account_id) ON DELETE CASCADE,
    created_at       INTEGER NOT NULL
);

-- 谁用了谁的码。一个账号**只能被邀请一次** ——
-- 否则用户注册后再填一次别人的码，就能无限刷邀请奖励。
CREATE TABLE IF NOT EXISTS invite_uses (
    id                 INTEGER PRIMARY KEY AUTOINCREMENT,
    code               TEXT NOT NULL,
    inviter_account_id TEXT NOT NULL REFERENCES accounts(account_id) ON DELETE CASCADE,
    invitee_account_id TEXT NOT NULL UNIQUE REFERENCES accounts(account_id) ON DELETE CASCADE,
    created_at         INTEGER NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_invite_uses_inviter ON invite_uses(inviter_account_id);

-- ===========================================================================
-- 邀请奖励（**独立记录，不并进 account_plans**）
-- ===========================================================================
-- 站长选的是"与套餐分开显示"，所以这里是一层**可加的额外额度**：
--
--   实际可用流量 = 套餐的 traffic_limit_bytes + Σ 本表该项之和
--   实际可用设备 = 套餐的 device_limit        + Σ
--   实际到期时间 = 套餐的 expires_at          + Σ(duration_days) * 86400
--
-- 为什么不做成"直接改 account_plans 的字段"：
--   1. 套餐快照要能如实回答"当时到底给了什么"，被奖励改过之后就说不清了；
--   2. 奖励要能单独撤销（活动结束、发现刷号），改在套餐里就撤不回来；
--   3. 界面上要分开显示，分开存才不用去反推。
CREATE TABLE IF NOT EXISTS invite_rewards (
    id               INTEGER PRIMARY KEY AUTOINCREMENT,
    account_id       TEXT NOT NULL REFERENCES accounts(account_id) ON DELETE CASCADE,
    -- invitee：给新注册的人；inviter：给发码的人；manual：管理员手工补的
    reason           TEXT NOT NULL DEFAULT 'invitee'
                     CHECK (reason IN ('invitee', 'inviter', 'manual')),
    -- 来源码与对方账号，用于后台展示"这笔奖励是谁带来的"
    code             TEXT NOT NULL DEFAULT '',
    counterparty     TEXT NOT NULL DEFAULT '',
    traffic_bytes    INTEGER NOT NULL DEFAULT 0,
    device_count     INTEGER NOT NULL DEFAULT 0,
    duration_days    INTEGER NOT NULL DEFAULT 0,
    -- 折扣：0 = 无，20 = 8 折（减 20%）。只在后台分配套餐时用来预填，不改任何已有记录。
    discount_percent INTEGER NOT NULL DEFAULT 0 CHECK (discount_percent >= 0 AND discount_percent < 100),
    note             TEXT NOT NULL DEFAULT '',
    created_at       INTEGER NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_invite_rewards_account ON invite_rewards(account_id);

-- ===========================================================================
-- 邮箱验证码（注册 / 登录 / 找回密码）
-- ===========================================================================
-- ===========================================================================
-- 为什么验证码存哈希而不是明文
-- ===========================================================================
-- 验证码只有 6 位数字，明文存下来之后，任何一个能读到数据库的人
-- （备份文件、误发的 .db、宝塔的文件管理器）都能在有效期内直接登录
-- 任意账号 —— 而这正是"发验证码"想避免的事。存哈希之后，拿到库的人
-- 仍然要面对 10^6 的穷举，而验证码的有效期只有几分钟。
--
-- 哈希里混入 email 与 purpose：否则同一个 6 位码在多个账号之间
-- 是同一个哈希，一张彩虹表就能覆盖全部 100 万个取值。
--
-- ⚠️ **不存明文、也无法"再读出来"** —— 下游任何地方都不该依赖
-- "取回验证码"这个能力，只能重新发一个新的。
CREATE TABLE IF NOT EXISTS email_codes (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    -- 规范化后的邮箱（已转小写、已去空白）。它**不是**外键：
    -- 找回密码时我们会给"没注册过的邮箱"也走一遍同样的流程（只是不发信），
    -- 加外键会让那条路径写不进去，从而把"这个邮箱注册过吗"变成一个
    -- **通过报错**即可探测的接口。
    email       TEXT NOT NULL,
    -- register=注册验证；login=验证码登录；reset=找回密码。
    --
    -- ⚠️ 三种用途的**发信条件不一样**，别把它们混起来：
    --   register → 只有**未注册**的邮箱才发（注册的前提就是还没有账号）
    --   login    → 只有**已注册**的邮箱才发
    --   reset    → 只有**已注册**的邮箱才发
    -- 混用会有两个后果：登录码能拿去注册（等于绕过了"注册要验证邮箱"），
    -- 以及给从未在本站注册过的邮箱发"你的登录验证码"（纯骚扰信）。
    purpose     TEXT NOT NULL CHECK (purpose IN ('login', 'reset', 'register', 'ext_query')),
    code_hash   TEXT NOT NULL,
    -- 已尝试校验次数。超过上限后这一行直接作废 ——
    -- 不这么做的话，6 位码在有效期内可以被无限次猜。
    attempts    INTEGER NOT NULL DEFAULT 0,
    created_at  INTEGER NOT NULL,
    expires_at  INTEGER NOT NULL,
    -- 用掉之后置上时间。**一次性**：同一个码不能用两次。
    consumed_at INTEGER,
    ip          TEXT NOT NULL DEFAULT ''
);

-- 查"这个邮箱最近发过什么、最近一次是什么时候"用这个索引。
CREATE INDEX IF NOT EXISTS idx_email_codes_lookup
    ON email_codes(email, purpose, created_at);

-- 清理任务按过期时间扫。
CREATE INDEX IF NOT EXISTS idx_email_codes_expires ON email_codes(expires_at);

-- ===========================================================================
-- 每日流量快照（后台「数据统计」用）
-- ===========================================================================
-- ===========================================================================
-- 为什么需要它：上游给的是**累计值**，没有它就没有"趋势"
-- ===========================================================================
-- `account_plans.last_used_bytes` 是**当前累计**用量（观测值，会被覆盖）。
-- 只有它的话，后台只能回答"到现在一共用了多少"，回答不了"昨天用了多少"——
-- 因为历史值根本没留下来。而"这几天用量在涨还是在降"恰好是运营最想看的。
--
-- 所以每次观测到用量时，按天记一行快照。
--
-- ===========================================================================
-- 为什么同时存累计值与当日增量
-- ===========================================================================
--   used_bytes   当天最后一次观测到的**账号累计**用量
--                —— 有了它，冷启动/补算/对账都能从某一天往前看
--   delta_bytes  当天新用了多少（相对上一天的累计）
--                —— 趋势图直接用它，不必在读的时候再做一次"跨天相减"，
--                   而那件事在数据稀疏（某天没观测）时很容易算错
--
-- ⚠️ 已知的不准之处（写在这里，免得以后有人对着数字猜）：
--   1. 撤销/重发套餐会让账号累计值**变小**，那一天的增量记 0
--      （负增量没有意义，也不该倒扣）
--   2. 观测只在"用户取配置"时发生，所以一整天没连过的账号不会产生行，
--      那天的增量就是 0 —— 这是对的，但"没有行"和"用了 0"在数据上无法区分
CREATE TABLE IF NOT EXISTS usage_daily (
    -- 'YYYY-MM-DD'，**服务器本地日期**（站长看到的"每天"就是本地的每天）
    day         TEXT NOT NULL,
    account_id  TEXT NOT NULL,
    used_bytes  INTEGER NOT NULL DEFAULT 0,
    delta_bytes INTEGER NOT NULL DEFAULT 0,
    recorded_at INTEGER NOT NULL,
    PRIMARY KEY (day, account_id)
);

-- 趋势图按天聚合，这个索引直接服务它。
CREATE INDEX IF NOT EXISTS idx_usage_daily_day ON usage_daily(day);

-- 按账号查历史（账号详情页要用）。
CREATE INDEX IF NOT EXISTS idx_usage_daily_account ON usage_daily(account_id, day);

-- ===========================================================================
-- 每日连接时长（在线时长埋点）
-- ===========================================================================
-- ===========================================================================
-- 为什么做成"心跳累加"而不是"开始/结束两条记录"
-- ===========================================================================
-- 会话式记录要配对：客户端报"开始"，再报"结束"，两者相减得时长。
-- 但客户端**会被杀掉**（用户清后台、手机重启、系统回收），
-- 那种情况下"结束"永远不会到，会话就永远开着 —— 后台会看到一个
-- 跑了几百小时的会话，而真实时长根本无从判断。
--
-- 心跳累加没有这个问题：客户端在连着的时候每 60 秒报一次，
-- 服务端把"距上次心跳的时间"累加到当天（有上限，见 heartbeatMaxGapSeconds）。
-- 客户端被杀 = 心跳停了 = 不再累加，天然正确。
-- 节点使用次数：每次取配置且客户端指定了节点时 +1（按天累计）。
-- 用于「节点使用排行」——哪些节点真的被用户选中在用。
-- 注意：客户端发空节点名（内核自动选择）时无法归因到具体节点，不计数。
CREATE TABLE IF NOT EXISTS node_usage (
    day         TEXT NOT NULL,
    node_name   TEXT NOT NULL,
    uses        INTEGER NOT NULL DEFAULT 0,
    last_used_at INTEGER NOT NULL,
    PRIMARY KEY (day, node_name)
);

CREATE INDEX IF NOT EXISTS idx_node_usage_day ON node_usage(day);

CREATE TABLE IF NOT EXISTS connection_daily (
    day         TEXT NOT NULL,
    account_id  TEXT NOT NULL,
    device_id   TEXT NOT NULL DEFAULT '',
    seconds     INTEGER NOT NULL DEFAULT 0,
    updated_at  INTEGER NOT NULL,
    PRIMARY KEY (day, account_id, device_id)
);

CREATE INDEX IF NOT EXISTS idx_connection_daily_day ON connection_daily(day);

-- 心跳游标：每台设备上一次心跳是什么时候。
--
-- ===========================================================================
-- 为什么需要单独一张表（而不是复用 devices.last_seen_at）
-- ===========================================================================
-- 算"这次心跳与上次之间过了多久"必须知道**上一次心跳的时刻**，而这个时刻
-- 只有心跳这条路径会用。复用 devices.last_seen_at 会污染它：
-- 那个字段还承担"设备最近出现"（登录、取配置都会写），
-- 混进来之后"在线时长"会被登录动作算出一段根本没在用的时间。
--
-- 一台设备一行，几十字节，而且设备删掉之后由清理任务回收（400 天）。
CREATE TABLE IF NOT EXISTS connection_cursor (
    device_id   TEXT PRIMARY KEY,
    account_id  TEXT NOT NULL DEFAULT '',
    last_at     INTEGER NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_connection_cursor_last ON connection_cursor(last_at);

-- ===========================================================================
-- 全局连接计数（单行表）
-- ===========================================================================
-- ===========================================================================
-- 为什么必须在这里建（否则新装的面板永远没有这张表）
-- ===========================================================================
-- 这张表最早是在 store.go 的**版本 18 迁移分支**里建的（CREATE TABLE IF NOT
-- EXISTS ... 写在 if version < 18 里面）。那个分支只在**已有库升级**时才会跑到：
-- 全新库走的是另一条路 —— ensureSchema 先执行本文件（schema.sql）把版本直接记成
-- 当前值，然后就返回了，**根本不会进入任何 upgrade 分支**。
--
-- 结果：全新安装 / 重置库 / 测试用的临时库都**没有 app_stats**，
-- 而 RecordConnection 的错误在取配置路径上是 `_ = s.store.RecordConnection(...)`
-- 被吞掉的 —— 于是"总连接/今日连接"永远是 0，且没有任何报错。
-- （实测：新库上 /api/v1/stats 之外的计数全部静默失效。）
--
-- 所以表定义必须放在这里（schema.sql 是新库的唯一真相来源），store.go 里
-- 的版本 18 分支只负责"老库升级时补上"。两处定义保持一致。
CREATE TABLE IF NOT EXISTS app_stats (
    id               INTEGER PRIMARY KEY CHECK (id = 1),
    total_connections INTEGER NOT NULL DEFAULT 0,
    today_connections INTEGER NOT NULL DEFAULT 0,
    today_date        TEXT NOT NULL DEFAULT ''
);
-- ===========================================================================
-- 每日线路流量快照（**这是准确的**那个）
-- ===========================================================================
-- ===========================================================================
-- 为什么必须按"线路"记，而不是按账号
-- ===========================================================================
-- 上游的 `subscription-userinfo` 报的是**整条订阅线路**的累计用量 ——
-- 一条线路通常被**多个账号共用**（本站就是：一条线路服务全部 25 个账号）。
--
-- 也就是说：**"某个账号用了多少"在上游这一侧根本不存在**。
-- 之前的做法是把"线路累计 − 该套餐首次观测时的线路累计"当成账号用量，
-- 结果每个账号都显示成"整条线路的用量"（线上实测老账号都是 700–900 GB，
-- 而线路总量才 1024 GB）。那样的数字不但没用，还会把日趋势图放大 N 倍
--（N = 当天活跃的账号数，因为每个账号的日增量都≈整条线路的日增长）。
--
-- 所以：
--   · **线路级**是准确的 → 用它画趋势图、算总用量
--   · **账号级**只有在"这个账号独占一条线路"时才成立 → 由页面判断后显示
--
-- 思路与 usage_daily 完全一致（累计 + 当日增量），只是维度换成线路。
CREATE TABLE IF NOT EXISTS upstream_daily (
    day         TEXT NOT NULL,
    upstream_id INTEGER NOT NULL,
    -- 观测到的**线路累计**用量（upload + download）
    used_bytes  INTEGER NOT NULL DEFAULT 0,
    -- 上游报的线路总上限（0 = 不限）
    total_bytes INTEGER NOT NULL DEFAULT 0,
    -- 当天新用了多少（相对上一次观测/上一天）
    delta_bytes INTEGER NOT NULL DEFAULT 0,
    recorded_at INTEGER NOT NULL,
    PRIMARY KEY (day, upstream_id)
);

CREATE INDEX IF NOT EXISTS idx_upstream_daily_day ON upstream_daily(day);

-- ===========================================================================
-- 账号用量（**客户端上报**，唯一能拆到每个账号的来源）
-- ===========================================================================
-- ===========================================================================
-- 为什么只能靠客户端报
-- ===========================================================================
-- 上游（机场）只报**整条线路**的累计用量，而本站一条线路服务全部账号 ——
-- 所以服务端无论怎么算都拆不出"某个账号用了多少"（上面 upstream_daily 那段
-- 已经解释过）。**唯一**知道"这台设备自己走了多少流量"的地方，是客户端里
-- 那个内核自己的计数器。
--
-- 所以：客户端每 60 秒（与心跳同一拍）把内核的**代理流量累计值**报上来，
-- 服务端与这台设备上次报的值相减，得到"这一段时间用了多少"，
-- 累加进当天。
--
-- ===========================================================================
-- 三个必须处理的情况（都是"计数器会倒退或重置"）
-- ===========================================================================
--   1. 客户端重启 / 内核重启 → 计数器从 0 重新开始 → 记为"新基线"，不记负数
--   2. 同一台设备换了账号 → 计数器还是内核的累计值，不能算到新账号头上
--      → 换账号时视为新基线
--   3. 客户端时钟、网络重放 → 服务端只信"上报值之间的差"，且要求单调不减；
--      倒退一律按"重置"处理（最多漏记一段，不会凭空多记）
--
-- ⚠️ 口径：只统计**走了代理节点的流量**（客户端按连接的 chains 过滤掉
-- DIRECT/REJECT）。所以它比"内核处理的总流量"小 —— 后者包含直连的国内流量，
-- 拿它当用量会把用户的国内流量也算进去。
CREATE TABLE IF NOT EXISTS account_traffic_daily (
    day         TEXT NOT NULL,
    account_id  TEXT NOT NULL,
    -- 当天累计的上报用量
    used_bytes  INTEGER NOT NULL DEFAULT 0,
    -- 最近一次上报的时刻（便于排查"这个账号多久没上报了"）
    updated_at  INTEGER NOT NULL,
    PRIMARY KEY (day, account_id)
);

CREATE INDEX IF NOT EXISTS idx_account_traffic_daily_day ON account_traffic_daily(day);

CREATE INDEX IF NOT EXISTS idx_account_traffic_daily_account
    ON account_traffic_daily(account_id, day);

-- 每台设备最近一次上报的**累计值**（客户端计数器，会随客户端重启归零）。
--
-- 服务端靠它算增量；上报值比上次小 = 客户端/内核重启 = 新基线。
--
-- ⚠️ 不要再在这里存一份"总量"：总量的唯一来源是 account_traffic_daily 的求和。
-- 两个地方各存一份迟早会不一致，而站长看到两个不一样的数字时无从判断信哪个。
CREATE TABLE IF NOT EXISTS device_traffic_cursor (
    device_id        TEXT PRIMARY KEY,
    account_id       TEXT NOT NULL DEFAULT '',
    -- 设备上次上报的累计用量（客户端口径）
    last_total_bytes INTEGER NOT NULL DEFAULT 0,
    last_at          INTEGER NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_device_traffic_cursor_last ON device_traffic_cursor(last_at);

-- ===========================================================================
-- 风控：异常流量与刷号
-- ===========================================================================
--
-- ===========================================================================
-- 为什么账号的"临时封禁"不新增一个 status 取值
-- ===========================================================================
-- accounts.status 上有 CHECK (status IN ('pending','active','disabled'))，
-- 而 SQLite **不能修改约束** —— 加一个 'banned' 就得重建整张账号表
-- （建新表→拷数据→删旧表→改名）。账号表是最不能出错的一张表，
-- 为了一个用字段就能表达的状态去重建它，风险与收益不成比例。
--
-- 所以临时封禁 = status='disabled' + ban_until > 0：
--
--   · ban_until = 0            → 站长手动禁用（永久，直到手动放行）
--   · ban_until > 现在          → **临时封禁中**（到期自动恢复 active）
--   · ban_until <= 现在（过期） → 校验时自动恢复 active 并清空原因
--
-- 两者的实际效果一样（都进不来），区别只在"会不会自己好"。
-- ⚠️ 这两列对已有库由 store.go 的 v11 迁移补上（ADD COLUMN 是幂等的），
--    这里的 CREATE TABLE 只负责全新库。
CREATE TABLE IF NOT EXISTS traffic_samples (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    account_id TEXT NOT NULL,
    device_id  TEXT NOT NULL DEFAULT '',
    -- 服务端接收到这一拍的 Unix 秒（**不是**客户端报的时间：客户端时钟不可信）
    at         INTEGER NOT NULL,
    -- 这一拍的增量字节数（服务端用两次累计值相减算出来的）
    bytes      INTEGER NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_traffic_samples_account_at ON traffic_samples(account_id, at);

-- ===========================================================================
-- device_account_bindings：一台设备**历史上**绑过哪些账号
-- ===========================================================================
-- 为什么需要单独一张表：devices.account_id 只存"当前绑的是谁"。
-- 一旦设备换了账号（关掉「一台设备只能绑一个账号」时会发生），
-- 上一条绑定关系就被覆盖了 —— 而"这台设备一共绑过几个账号"
-- 恰恰是刷号的判据。
--
-- 写入时机：登录时设备与账号绑定的那一刻。用 INSERT OR IGNORE，
-- 所以同一对 (device_id, account_id) 只留第一次的时间。
CREATE TABLE IF NOT EXISTS device_account_bindings (
    device_id     TEXT NOT NULL,
    account_id    TEXT NOT NULL,
    first_seen_at INTEGER NOT NULL,
    PRIMARY KEY (device_id, account_id)
);

CREATE INDEX IF NOT EXISTS idx_device_account_bindings_device
    ON device_account_bindings(device_id);

-- ===========================================================================
-- abuse_actions：每一次自动封禁都留一条，供后台展示与人工复核
-- ===========================================================================
-- 为什么不做成"只写日志"：站长在后台要能回答"这人为什么被封"，
-- 而 journalctl 里那行日志对站长不可见。封禁是可申诉的动作，
-- 证据（哪条规则、当时的数字）必须和账号放在一起。
CREATE TABLE IF NOT EXISTS abuse_actions (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    account_id TEXT NOT NULL,
    device_id  TEXT NOT NULL DEFAULT '',
    -- traffic_hour / traffic_burst / accounts_per_device / accounts_per_ip
    rule       TEXT NOT NULL,
    -- 人话的细节，例如 "1 小时内 213.4 GB" —— 直接进告警邮件与后台
    detail     TEXT NOT NULL DEFAULT '',
    -- 实际写给用户看的原因（站长可在后台改）
    reason     TEXT NOT NULL DEFAULT '',
    created_at INTEGER NOT NULL,
    -- 解封时间（Unix 秒）
    until      INTEGER NOT NULL DEFAULT 0
);

CREATE INDEX IF NOT EXISTS idx_abuse_actions_account ON abuse_actions(account_id, created_at);

-- ===========================================================================
-- 测速：外部测速机上报的结果，以及由此生成的"节点速率榜"
-- ===========================================================================
--
-- ===========================================================================
-- 为什么测速放在服务端而不是让每个客户端自己测
-- ===========================================================================
-- 测一次要 4–6 GB。原因是 TCP 慢启动：要量出 1Gbps 必须持续下载好几秒
--（1Gbps × 5s ≈ 600MB/节点），几十个节点就是几十 GB。
--
-- 让每个用户的手机去测 = 拿用户的套餐额度做我们自己的事，第二天用户
-- 就会发现流量没了。所以由**站长自己的测速机**（家宽千兆那台 Linux）
-- 定时跑一轮，把结果上报到这里，再由服务端下发给所有客户端 ——
-- 用户 0 流量，且新装的用户一上线就有榜。
--
-- ===========================================================================
-- 两层的分工
-- ===========================================================================
--   speedtest_runs     一次测速（谁跑的、什么时候、覆盖多少节点）
--   speedtest_samples  这一轮里每个节点一条（速度、耗时、延时）
--
-- 榜单**不单独存**：它是"最近一轮的 samples 按速度排序"。单独存一份
-- 快照迟早会和样本对不上，而那时候没人说得清该信哪个。
CREATE TABLE IF NOT EXISTS speedtest_runs (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    -- 计划里的档位名（"晚高峰" / "空闲"），由站长在后台排的班次决定
    slot        TEXT NOT NULL DEFAULT '',
    -- 测速机自报的名字（有多台测速机时用来区分）
    agent       TEXT NOT NULL DEFAULT '',
    started_at  INTEGER NOT NULL,
    finished_at INTEGER NOT NULL DEFAULT 0,
    node_count  INTEGER NOT NULL DEFAULT 0,
    -- 测速机自己的出口备注（"家宽千兆"之类），排查时有用
    note        TEXT NOT NULL DEFAULT ''
);

CREATE INDEX IF NOT EXISTS idx_speedtest_runs_finished ON speedtest_runs(finished_at DESC);

CREATE TABLE IF NOT EXISTS speedtest_samples (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    run_id     INTEGER NOT NULL REFERENCES speedtest_runs(id) ON DELETE CASCADE,
    -- 节点名（客户端看到的名字）。匹配不上名字的样本会被直接丢掉 ——
    -- 见 cncp/speedtest.go 里"为什么宁可丢样本也不要猜"。
    name       TEXT NOT NULL,
    -- 归一化后的名字（去空格/大小写），匹配的第二道防线
    name_key   TEXT NOT NULL DEFAULT '',
    -- 节点地址（server:port），便于排查"同名不同节点"的情况
    endpoint   TEXT NOT NULL DEFAULT '',
    -- 平均速度 / 最大速度，单位 bit/s
    avg_bps    INTEGER NOT NULL DEFAULT 0,
    max_bps    INTEGER NOT NULL DEFAULT 0,
    -- 这次测速实际下载了多少字节、花了多久（判断结果可不可信）
    bytes      INTEGER NOT NULL DEFAULT 0,
    duration_ms INTEGER NOT NULL DEFAULT 0,
    -- HTTPS 延迟（毫秒），0 = 没测
    latency_ms  INTEGER NOT NULL DEFAULT 0,
    created_at INTEGER NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_speedtest_samples_run ON speedtest_samples(run_id, avg_bps DESC);
CREATE INDEX IF NOT EXISTS idx_speedtest_samples_key ON speedtest_samples(name_key);

-- ===========================================================================
-- 客户端日志（站长 2026-09-26：面板里直接看授权用户的日志内容）
-- ===========================================================================
-- 为什么要有这张表：在此之前，站长要拿到用户的日志只能"让用户分享文件"——
-- 用户不会操作、或者嫌麻烦，排查就卡住了。现在被授权的账号可以把日志**传上来**，
-- 站长在账号页直接看。
--
-- 三条设计约束：
--   1. **每台设备只留最新一份**（PRIMARY KEY 是 account_id + device_id）：
--      日志是"当前现场"，不是历史归档。留多份会让库无限长大，也没人去看旧的。
--   2. **内容有上限**（见 cncp.Service.SaveClientLog 的 MaxClientLogBytes）：
--      客户端只传尾部若干 KB，服务端再兜一道，避免一条请求把库写爆。
--   3. **只有被授权的账号能写**（accounts.log_enabled）：这张表里的东西
--      本质上是用户设备上的诊断信息，不能被未授权的客户端塞进来。
CREATE TABLE IF NOT EXISTS client_logs (
    account_id     TEXT NOT NULL REFERENCES accounts(account_id) ON DELETE CASCADE,
    device_id      TEXT NOT NULL,
    -- 平台（android / windows）与客户端版本，站长据此判断"这段日志是哪端哪个版本"
    platform       TEXT NOT NULL DEFAULT '',
    client_version TEXT NOT NULL DEFAULT '',
    -- 设备名（Moto G / DESKTOP-XXX），比 device_id 好认
    device_name    TEXT NOT NULL DEFAULT '',
    size_bytes     INTEGER NOT NULL DEFAULT 0,
    content        TEXT NOT NULL,
    updated_at     INTEGER NOT NULL,
    PRIMARY KEY (account_id, device_id)
);

CREATE INDEX IF NOT EXISTS idx_client_logs_account ON client_logs(account_id, updated_at DESC);

-- ===========================================================================
-- 外部开发者 API Key（2026-10-15 站长要求）
-- ===========================================================================
-- 给第三方开发者发的凭据：他们拿它调用"客户端能做的那些接口"，
-- 外加管理**自己账号**的能力。**不含任何管理类接口**。
--
-- 为什么存哈希而不是明文（与 client_sessions / admin_sessions 同一套做法）：
-- 数据库被拖走时，明文 Key 等于把所有人的访问权一起送出去；存哈希之后
-- 攻击者拿到的只是一堆摘要。而且明文只在**创建那一刻**显示一次，
-- 之后任何人（包括站长）都查不回来 —— 忘了就换一个。
--
-- key_prefix 是为**列表可读性**留的：后台要能显示 "cncp_a1b2…" 这样的
-- 前几位让人认出"这是哪一把"，否则一屏 hashed 值谁也对不上号。
CREATE TABLE IF NOT EXISTS api_keys (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    account_id    TEXT NOT NULL REFERENCES accounts(account_id) ON DELETE CASCADE,
    key_hash      TEXT NOT NULL UNIQUE,
    key_prefix    TEXT NOT NULL DEFAULT '',
    -- 备注：站长/用户自己写"给谁用的、干什么用"
    label         TEXT NOT NULL DEFAULT '',
    status        TEXT NOT NULL DEFAULT 'active'
                  CHECK (status IN ('active', 'disabled')),

    -- ---- 配额 ----
    --
    -- quota_mode 决定 quota_limit 怎么算：
    --   total   = 总共这么多次，用完为止（周期字段无意义）
    --   period  = 每个周期这么多次，到点自动重置
    quota_mode    TEXT NOT NULL DEFAULT 'total'
                  CHECK (quota_mode IN ('total', 'period')),
    -- 周期长度：day / week / month / quarter / year（quota_mode = period 时用）
    quota_period  TEXT NOT NULL DEFAULT 'month'
                  CHECK (quota_period IN ('day', 'week', 'month', 'quarter', 'year')),
    -- 0 表示不限次数（但保留 Key 本身，用于"只认证不限额"的开发者）
    quota_limit   INTEGER NOT NULL DEFAULT 0 CHECK (quota_limit >= 0),

    -- 有效期（0 = 不限期）。它与配额是两件事：
    -- 配额管"能用多少次"，它管"到什么时候为止不能用"。
    expires_at    INTEGER NOT NULL DEFAULT 0,

    -- source 区分这把 Key 是哪来的：manual（站长手动发）/ plan（随套餐发）。
    -- 撤销套餐时只该动 plan 那把 —— 手动发的那把是站长单独答应的。
    source        TEXT NOT NULL DEFAULT 'manual'
                  CHECK (source IN ('manual', 'plan')),
    plan_name     TEXT NOT NULL DEFAULT '',

    created_at    INTEGER NOT NULL,
    last_used_at  INTEGER NOT NULL DEFAULT 0,
    -- 最近一次用它的 IP（排查"是不是被盗用了"时第一眼要看的东西）
    last_used_ip  TEXT NOT NULL DEFAULT ''
);

CREATE INDEX IF NOT EXISTS idx_api_keys_account ON api_keys(account_id);

-- ---------------------------------------------------------------------------
-- API 用量（按 Key 记"这个周期用掉了多少次"）
-- ---------------------------------------------------------------------------
-- 为什么单独一张表而不是在 api_keys 上加一列：
--   1. 要能按**周期**重置（period 模式），而重置需要知道"当前周期是哪一个"
--      —— period_start 就是那个锚点；
--   2. 每次调用都要 +1，这是热路径。放在单独一张窄表上，
--      写它不会碰 api_keys 那行、也不会影响读 Key 的查询。
--
-- 一行 = 一个 Key 的**当前**周期。换周期时把 period_start 前移、used 归零。
CREATE TABLE IF NOT EXISTS api_usage (
    key_id       INTEGER PRIMARY KEY REFERENCES api_keys(id) ON DELETE CASCADE,
    used         INTEGER NOT NULL DEFAULT 0,
    -- 当前周期的起点（Unix 秒）。total 模式下没有意义，写创建时间即可。
    period_start INTEGER NOT NULL DEFAULT 0,
    updated_at   INTEGER NOT NULL DEFAULT 0
);

-- ---------------------------------------------------------------------------
-- API 调用流水（按天聚合，不是逐条）
-- ---------------------------------------------------------------------------
-- 逐条记录会让这张表按调用量线性膨胀（一个开发者一秒能打几十次），
-- 而站长真正要看的只是"这几天各调了多少、调的哪个接口"。
-- 所以按 (key_id, day, endpoint) 聚合，一条 UPDATE 就完事。
CREATE TABLE IF NOT EXISTS api_call_log (
    key_id    INTEGER NOT NULL REFERENCES api_keys(id) ON DELETE CASCADE,
    day       TEXT NOT NULL,
    endpoint  TEXT NOT NULL DEFAULT '',
    calls     INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (key_id, day, endpoint)
);

CREATE INDEX IF NOT EXISTS idx_api_call_log_day ON api_call_log(day);

-- ===========================================================================
-- upstream_cache：上游订阅内容的**落盘**副本
-- ===========================================================================
-- 与内存缓存（cncp/upstreamcache.go）配套，专门用于「进程重启 + 上游把
-- 面板服务器 IP 拦掉」这种情形 —— 2026-10-25 的真实事故：上游 WAF 对
-- 124.220.0.170 一律返回 403，重启后内存缓存为空，于是该上游下**所有**
-- 用户取配置都拿到「订阅源暂不可用」。
--
-- 为什么主键是指纹而不是 upstream_id：
--   套餐可以自带订阅地址（account_plans.upstream_url_enc），那种上游在
--   内存里是没有 id 的临时对象（ID = 0）。用 id 当主键会让所有"自带地址"
--   的套餐挤在同一行互相覆盖，外键也指不到任何行。
--   指纹 = sha256(地址 + "\n" + UA) 前 16 字节，见 store.UpstreamFingerprint。
--
-- 刻意**不加外键**：upstream_id 允许为 0（套餐自带地址），
-- 该列只用于排查与清理，不承担引用完整性。
CREATE TABLE IF NOT EXISTS upstream_cache (
    cache_key   TEXT PRIMARY KEY,
    upstream_id INTEGER NOT NULL DEFAULT 0,
    label       TEXT NOT NULL DEFAULT '',
    user_agent  TEXT NOT NULL DEFAULT '',
    body        BLOB NOT NULL,
    headers     TEXT NOT NULL DEFAULT '{}',
    fetched_at  INTEGER NOT NULL
);

-- ===========================================================================
-- online_peak_daily：每天的同时在线人数峰值
-- ===========================================================================
-- 为什么不在查询时现算：
--   在线人数是**瞬时值**，事后无法从 devices.last_seen_at 反推"昨天 21:30 有几个人挂着"。
--   只能定时采样、当场取最大值记下来。所以这张表是**写多读少**的采样结果表。
--
-- 为什么不复用 app_stats：
--   app_stats 存的是累计量（总注册数、总流量），是单调增的计数器。
--   峰值不是累计量 —— 今天 30、明天 10 是完全正常的（人少了），
--   塞进累计表会让"总量"的含义被污染。
--
-- samples 列是**可信度**：进程只在运行时采样，今天只跑了 5 分钟就只有几个样本，
--   那时的"峰值"没有代表性。后台据此提示"当天数据不完整"，而不是假装它准确。
CREATE TABLE IF NOT EXISTS online_peak_daily (
    day         TEXT PRIMARY KEY,
    peak        INTEGER NOT NULL DEFAULT 0,
    samples     INTEGER NOT NULL DEFAULT 0,
    recorded_at INTEGER NOT NULL
);

-- ===========================================================================
-- 节点筛选模板
-- ===========================================================================
-- 站长要"按不同的上游筛不同的节点"：同一条线路给香港、另一条给日本，
-- 而套餐模板只有一个 allowed_nodes 列，表达不了"哪个上游用哪份名单"。
-- 所以单独做成两层：
--
--   node_filters       模板本身（名字、备注、开关）
--   node_filter_rules  模板里的一条条规则：某个上游 + 保留还是排除 + 节点名
--
-- 套餐通过 plans.node_filter_id 引用模板；生成配置时按「当前正在用的上游」
-- 挑出匹配的规则（upstream_id = 0 表示对任何上游都生效），然后才套套餐
-- 自己的 allowed_nodes / blocked_nodes。
--
-- 为什么不复用 rewrite_profiles.node_sources：那一列从来没被读取过
-- （生成管线里没有任何消费方），填进去等于存了个摆设，站长会以为自己
-- 筛了节点而实际没筛 —— 这比没有这个功能更糟。
CREATE TABLE IF NOT EXISTS node_filters (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    name        TEXT NOT NULL UNIQUE,
    note        TEXT NOT NULL DEFAULT '',
    -- 0 = 停用：套餐还引用着它，但生成配置时不套规则。
    -- 留着引用关系是为了"临时关掉看看效果"，不必先解绑套餐。
    enabled     INTEGER NOT NULL DEFAULT 1 CHECK (enabled IN (0, 1)),
    created_at  INTEGER NOT NULL,
    updated_at  INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS node_filter_rules (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    filter_id   INTEGER NOT NULL REFERENCES node_filters(id) ON DELETE CASCADE,
    -- 0 = 对所有上游生效（模板里没配具体上游时的兜底）
    upstream_id INTEGER NOT NULL DEFAULT 0,
    -- allow = 只保留这些节点（白名单）；block = 移除这些节点（黑名单）
    mode        TEXT NOT NULL DEFAULT 'block' CHECK (mode IN ('allow', 'block')),
    -- 节点名列表（JSON 数组，支持 * 通配符）
    nodes       TEXT NOT NULL DEFAULT '[]',
    sort_order  INTEGER NOT NULL DEFAULT 0,
    created_at  INTEGER NOT NULL,
    updated_at  INTEGER NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_node_filter_rules_filter
    ON node_filter_rules (filter_id, upstream_id, sort_order);

-- ===========================================================================
-- payment_orders —— 支付对接的订单账本
-- ===========================================================================
-- 支付平台回调时，这里查/写订单；发放成功与否以此表为准，不靠回调次数。
--
-- 为什么要有这张表，而不是「回调来了就直接开套餐」：
--   · 支付平台会重试回调（易支付默认重试 5 次、间隔递增）。没有账本，
--     同一笔钱会开 N 次套餐；
--   · 出事时站长要能回答「这人到底付了没有、付了几次、开了什么」；
--   · 金额与套餐的对应关系必须留痕，否则事后对不上账。
--
-- order_no 是商户订单号，由下单方生成或由 /api/pay/create 分配，全局唯一。
CREATE TABLE IF NOT EXISTS payment_orders (
  id            INTEGER PRIMARY KEY AUTOINCREMENT,
  order_no      TEXT NOT NULL UNIQUE,
  trade_no      TEXT NOT NULL DEFAULT '',
  account_id    TEXT NOT NULL DEFAULT '',
  plan_id       INTEGER NOT NULL DEFAULT 0,
  plan_name     TEXT NOT NULL DEFAULT '',
  duration_days INTEGER NOT NULL DEFAULT 0,
  amount_cents  INTEGER NOT NULL DEFAULT 0,
  status        TEXT NOT NULL DEFAULT 'pending',
  grant_id      TEXT NOT NULL DEFAULT '',
  note          TEXT NOT NULL DEFAULT '',
  raw           TEXT NOT NULL DEFAULT '',
  created_at    INTEGER NOT NULL,
  paid_at       INTEGER NOT NULL DEFAULT 0
);

CREATE INDEX IF NOT EXISTS idx_payment_orders_status
  ON payment_orders (status, created_at);
CREATE INDEX IF NOT EXISTS idx_payment_orders_account
  ON payment_orders (account_id, created_at);

-- ===========================================================================
-- 用户配置云端备份（客户端「备份与恢复」的服务端存储）
-- ===========================================================================
-- 每个账号一份最新配置（覆盖式）：客户端把应用偏好整包 PUT 上来，换设备
-- 或重装时 GET 回去。内容只有界面偏好，**没有节点与订阅** —— 节点跟着
-- 账号的套餐走，换设备时重新取配置就能拿到；把节点也存进备份，只会让
-- "我在 A 设备删掉的节点在 B 设备复活"。
--
-- 为什么不存历史版本：手动同步靠"最新一份"就够，历史只会让
-- 「我恢复的到底是哪一份」变得更难回答。
CREATE TABLE IF NOT EXISTS account_backups (
  account_id TEXT PRIMARY KEY,
  config     TEXT NOT NULL,
  updated_at INTEGER NOT NULL
);

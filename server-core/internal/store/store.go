// Package store 是新服务端的持久化层。
//
// 它比现有 PHP 面板的「文档存储」多做三件事，每一件都对应一类已经真实发生过的问题：
//
//  1. **真正的 schema**。字段类型、非空、枚举取值、唯一性、外键都由数据库保证。
//     文档存储时代这些全靠应用代码"每次记得检查"，漏一次就是静默的数据损坏。
//
//  2. **事务边界清晰**。每个写操作是一个事务。文档存储的「读-改-写」
//     需要整个集合加文件锁来防丢更新 —— 那等于把所有写串行化。
//
//  3. **敏感字段集中加密**。以 `_enc` 结尾的列统一走 SealField/OpenField，
//     不会出现"新增字段时忘了加密"。
package store

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

//go:embed schema.sql
var schemaFS embed.FS

// SchemaVersion 是当前 schema 的版本号。
//
// 每次改 schema.sql 都要 +1，并在 ensureSchema 里补上对应的迁移分支。
// 不做"自动 diff 建表"那套：自动迁移在出问题时无法回滚，
// 而单机面板的迁移完全可以写成人能看懂的显式步骤。
//
// 版本历史：
//
//	1  初始 schema
//	2  public_links 增加 owner_account_id
//	   （一次性设密链接需要知道"给哪个账号设密码"，否则只能 404）
//	3  新增 link_usage 表
//	   （公开订阅的用量基线必须按链接记，不能借用 upstream_usage：
//	    那条表的外键要求必须有 upstream_id，而线上多数公开链接没有关联上游，
//	    结果是流量上限永远不生效）
//	4  新增邀请码三张表：invite_codes / invite_uses / invite_rewards
//	5  新增 email_codes 表（验证码登录 / 找回密码）
//	6  email_codes.purpose 增加 'register'（注册也要邮箱验证）
//	7  新增 usage_daily / connection_daily（后台「数据统计」）
//	8  新增 connection_cursor（在线时长心跳的游标）
//	9  新增 upstream_daily（线路级每日流量）
//	   （上游只报"整条线路"的用量，而一条线路通常被多个账号共用 ——
//	    账号级用量在上游这一侧根本不存在，详见 schema.sql 里的说明）
//	10 新增 account_traffic_daily / device_traffic_cursor
//	   （账号用量改由**客户端上报**：只有客户端的内核知道自己走了多少代理流量）
//	20 api_keys.source / plan_name（区分「手动发」与「随套餐发」）
//	19 外部开发者 API：api_keys / api_usage / api_call_log 三张表，
//	   外加 plans 上的套餐级 API 配额三列
//	   （2026-10-15 站长要求：给第三方开发者发 Key、按次数配额度）
//	23 plans.price_cents / listed / sort_order
//	   （客户端「套餐」页的目录：价格、是否上架、排序；R-045 从主工程反向移植）
//	24 account_plans.traffic_reset_at + online_peak_daily
//	   （已分配套餐可定时清空已用流量；同时在线人数的每日峰值改为采样记录）
const SchemaVersion = 28

// Store 是数据库句柄。
type Store struct {
	db     *sql.DB
	key    []byte // 字段级加密密钥（32 字节）
	encKey string // 上面这把密钥的 base64 形式，便于写进 settings
	path   string
}

// Open 打开（必要时创建）数据库。
//
// 数据库旁边的 `master.key` 保存字段级加密密钥。
// 为什么不把密钥放在库里：备份数据库文件是很常见的操作（也常常被随手传出去），
// 密钥与数据分开存放时，单独泄露一份备份不会导致上游地址被解开。
func Open(path string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, fmt.Errorf("store: 无法创建目录：%w", err)
	}

	key, encoded, err := loadOrCreateMasterKey(path)
	if err != nil {
		return nil, err
	}

	dsn := "file:" + filepath.ToSlash(path) + "?_pragma=busy_timeout(10000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(ON)"

	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("store: 无法打开数据库：%w", err)
	}

	// SQLite 单写者模型：连接数放开只会加剧 SQLITE_BUSY，
	// 而这是一个单机面板，并发量根本不需要连接池。
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	db.SetConnMaxLifetime(0)

	if err := db.Ping(); err != nil {
		db.Close()

		return nil, fmt.Errorf("store: 无法连接数据库：%w", err)
	}

	handle := &Store{db: db, key: key, encKey: encoded, path: path}

	if err := handle.ensureSchema(); err != nil {
		db.Close()

		return nil, err
	}

	// 新库要落一个 0600 权限，避免同机其他用户读到
	_ = os.Chmod(path, 0600)

	return handle, nil
}

// Close 关闭数据库。
func (s *Store) Close() error {
	if s.db == nil {
		return nil
	}

	return s.db.Close()
}

// Path 返回数据库文件路径。
func (s *Store) Path() string { return s.path }

// EncryptionKey 返回字段级加密密钥的 base64 形式。
//
// 迁移工具需要它来把源面板解出来的明文重新加密进新库。
func (s *Store) EncryptionKey() string { return s.encKey }

// DB 暴露底层句柄，仅供同模块内的高级查询使用。
func (s *Store) DB() *sql.DB { return s.db }

func (s *Store) ensureSchema() error {
	if _, err := s.db.Exec(string(mustReadSchema())); err != nil {
		return fmt.Errorf("store: 建表失败：%w", err)
	}

	var version int
	err := s.db.QueryRow(`SELECT COALESCE(MAX(version), 0) FROM schema_migrations`).Scan(&version)
	if err != nil {
		return fmt.Errorf("store: 读取 schema 版本失败：%w", err)
	}

	if version > SchemaVersion {
		return fmt.Errorf(
			"store: 数据库 schema 版本是 %d，而本二进制只支持到 %d —— 请升级 cncp-server",
			version, SchemaVersion,
		)
	}

	if version == SchemaVersion {
		return nil
	}

	// 版本 0 = 全新库。
	//
	// 全新库是用**当前**的 schema.sql 建的，里面已经包含了历次升级的内容，
	// 所以不需要跑任何 ALTER —— 直接把版本记成当前值。
	// （早期版本在这里无条件插入 SchemaVersion，同时又跑了升级分支，
	// 于是同一个版本号被插两次，撞 UNIQUE 约束。）
	if version == 0 {
		if _, err := s.db.Exec(
			`INSERT INTO schema_migrations (version, applied_at, note) VALUES (?, ?, ?)`,
			SchemaVersion, time.Now().Unix(), "初始 schema",
		); err != nil {
			return fmt.Errorf("store: 写入 schema 版本失败：%w", err)
		}

		return nil
	}

	// ---- 逐级升级：只处理从已有版本到当前版本之间缺的那些步骤 ----
	//
	// 每一步都**单独记一个版本号**，而不是最后统一记成 SchemaVersion ——
	// 这样中途失败时，已经成功的那几步不会在下次启动时重跑。
	// （重跑 ALTER 会报 duplicate column，重跑数据迁移可能改坏数据。）
	if version < 2 {
		// public_links 增加 owner_account_id：
		// 一次性设密链接需要知道"给哪个账号设密码"。
		//
		// ADD COLUMN 是非破坏性的：已有行这一列为 NULL，语义正好是
		// "这条链接不知道属于谁" —— 设密链接会因此显示"链接已失效"，
		// 而那正是它在旧服务端上的实际行为（303 到登录页）。
		if err := s.addColumnIfMissing(
			"public_links", "owner_account_id",
			"TEXT REFERENCES accounts(account_id) ON DELETE SET NULL",
		); err != nil {
			return err
		}

		if _, err := s.db.Exec(
			`INSERT INTO schema_migrations (version, applied_at, note) VALUES (?, ?, ?)`,
			2, time.Now().Unix(), "public_links.owner_account_id",
		); err != nil {
			return fmt.Errorf("store: 写入 schema 版本失败：%w", err)
		}
	}

	if version < 3 {
		// link_usage 是**新表**，而 ensureSchema 在最开头就把整份 schema.sql
		// 跑了一遍（全是 CREATE TABLE IF NOT EXISTS），所以表已经建好了 ——
		// 这里只需要记版本号。
		//
		// 这一步刻意不写任何 DDL：重复执行 CREATE TABLE IF NOT EXISTS 是幂等的，
		// 而把建表语句抄到这里就变成了两份，迟早漂移。
		if _, err := s.db.Exec(
			`INSERT INTO schema_migrations (version, applied_at, note) VALUES (?, ?, ?)`,
			3, time.Now().Unix(), "link_usage",
		); err != nil {
			return fmt.Errorf("store: 写入 schema 版本失败：%w", err)
		}
	}

	if version < 4 {
		// 三张邀请相关的表都是**新表**，而 ensureSchema 在最开头就把整份
		// schema.sql 跑了一遍（全是 CREATE TABLE IF NOT EXISTS），
		// 所以表已经建好了 —— 这里只需要记版本号（与第 3 步同一个理由）。
		if _, err := s.db.Exec(
			`INSERT INTO schema_migrations (version, applied_at, note) VALUES (?, ?, ?)`,
			4, time.Now().Unix(), "invite_codes / invite_uses / invite_rewards",
		); err != nil {
			return fmt.Errorf("store: 写入 schema 版本失败：%w", err)
		}
	}

	if version < 5 {
		// email_codes 同样是**新表**，schema.sql 已经建好了。
		if _, err := s.db.Exec(
			`INSERT INTO schema_migrations (version, applied_at, note) VALUES (?, ?, ?)`,
			5, time.Now().Unix(), "email_codes",
		); err != nil {
			return fmt.Errorf("store: 写入 schema 版本失败：%w", err)
		}
	}

	if version < 6 {
		// ===========================================================================
		// email_codes.purpose 增加一个合法取值 —— 这一步**必须重建表**
		// ===========================================================================
		// 这是本次迁移与前面几处最不一样的地方：前面几步要么是加列
		//（ADD COLUMN 非破坏性），要么是新表（schema.sql 已经建好，只记版本号）。
		// 而 purpose 上有一个 CHECK 约束，SQLite **不支持修改约束**：
		//
		//	ALTER TABLE ... ALTER COLUMN   → SQLite 根本没这条语法
		//
		// 唯一的办法是"建新表 → 拷数据 → 删旧表 → 改名"，也就是这里做的。
		//
		// ⚠️ 顺序不能变，而且要在**同一个事务**里做完：
		// 中途失败（比如拷数据时断电）会在库里留下半截状态 ——
		// 要么表名对不上，要么数据只剩下前一半。
		if err := s.rebuildEmailCodesForRegisterPurpose(); err != nil {
			return err
		}

		if _, err := s.db.Exec(
			`INSERT INTO schema_migrations (version, applied_at, note) VALUES (?, ?, ?)`,
			6, time.Now().Unix(), "email_codes.purpose += register",
		); err != nil {
			return fmt.Errorf("store: 写入 schema 版本失败：%w", err)
		}
	}

	if version < 7 {
		// usage_daily / connection_daily 都是**新表**，schema.sql 已经建好了，
		// 这里只需要记版本号（与第 3、4、5 步同一个理由）。
		if _, err := s.db.Exec(
			`INSERT INTO schema_migrations (version, applied_at, note) VALUES (?, ?, ?)`,
			7, time.Now().Unix(), "usage_daily / connection_daily",
		); err != nil {
			return fmt.Errorf("store: 写入 schema 版本失败：%w", err)
		}
	}

	if version < 9 {
		// upstream_daily 也是**新表**，schema.sql 已经建好了。
		//
		// ⚠️ 这一步刻意**不改** usage_daily 的语义：它记的是账号级累计，
		// 在"一个账号独占一条线路"的部署里是准确的。本站是共用线路，
		// 所以后台页面不再把它当"这个账号的用量"显示 —— 那个判断在页面层做，
		// 而不是靠删数据（以后换成一人一条线路时它立刻又准了）。
		if _, err := s.db.Exec(
			`INSERT INTO schema_migrations (version, applied_at, note) VALUES (?, ?, ?)`,
			9, time.Now().Unix(), "upstream_daily",
		); err != nil {
			return fmt.Errorf("store: 写入 schema 版本失败：%w", err)
		}
	}

	if version < 8 {
		// connection_cursor 同样是**新表**（在线时长心跳的游标）。
		if _, err := s.db.Exec(
			`INSERT INTO schema_migrations (version, applied_at, note) VALUES (?, ?, ?)`,
			8, time.Now().Unix(), "connection_cursor",
		); err != nil {
			return fmt.Errorf("store: 写入 schema 版本失败：%w", err)
		}
	}

	if version < 10 {
		// account_traffic_daily / device_traffic_cursor 都是**新表**，
		// schema.sql 已经建好了，这里只记版本号（与第 3、4、5、7、8、9 步同）。
		//
		// 这一版开始，账号用量改由**客户端上报**提供（上游只报整条线路，
		// 服务端拆不出来 —— 见 schema.sql 里那两段的说明）。
		if _, err := s.db.Exec(
			`INSERT INTO schema_migrations (version, applied_at, note) VALUES (?, ?, ?)`,
			10, time.Now().Unix(), "account_traffic_daily / device_traffic_cursor",
		); err != nil {
			return fmt.Errorf("store: 写入 schema 版本失败：%w", err)
		}
	}

	if version < 11 {
		// 风控（异常流量 / 刷号）。
		//
		// 三张新表由 schema.sql 的 CREATE TABLE IF NOT EXISTS 建好（与第
		// 3、4、5、7、8、9、10 步同），这里只需补两列。
		//
		// 为什么是加列而不是新增一个 status 取值：accounts.status 上有 CHECK
		// 约束，SQLite 改约束必须重建整张表。临时封禁用 ban_until 表达就够了
		//（详见 schema.sql 末尾那一节）。
		if err := s.addColumnIfMissing(
			"accounts", "ban_until", "INTEGER NOT NULL DEFAULT 0",
		); err != nil {
			return err
		}

		if err := s.addColumnIfMissing(
			"accounts", "ban_reason", "TEXT NOT NULL DEFAULT ''",
		); err != nil {
			return err
		}

		if _, err := s.db.Exec(
			`INSERT INTO schema_migrations (version, applied_at, note) VALUES (?, ?, ?)`,
			11, time.Now().Unix(), "accounts.ban_until / ban_reason + 风控三表",
		); err != nil {
			return fmt.Errorf("store: 写入 schema 版本失败：%w", err)
		}
	}

	if version < 12 {
		// speedtest_runs / speedtest_samples 都是**新表**，schema.sql 已经建好了，
		// 这里只记版本号（与第 3、4、5、7、8、9、10、11 步同）。
		if _, err := s.db.Exec(
			`INSERT INTO schema_migrations (version, applied_at, note) VALUES (?, ?, ?)`,
			12, time.Now().Unix(), "speedtest_runs / speedtest_samples",
		); err != nil {
			return fmt.Errorf("store: 写入 schema 版本失败：%w", err)
		}
	}

	if version < 13 {
		// accounts.log_enabled：站长按账号开的"允许客户端落盘日志"。
		//
		// 用 ADD COLUMN 而不是重建表：非破坏性，老数据这一列取 DEFAULT 0
		// —— 语义正好是"没开过"，也就是老客户端继续不写日志。
		if err := s.addColumnIfMissing("accounts", "log_enabled", "INTEGER NOT NULL DEFAULT 0"); err != nil {
			return err
		}

		if _, err := s.db.Exec(
			`INSERT INTO schema_migrations (version, applied_at, note) VALUES (?, ?, ?)`,
			13, time.Now().Unix(), "accounts.log_enabled",
		); err != nil {
			return fmt.Errorf("store: 写入 schema 版本失败：%w", err)
		}
	}

	if version < 14 {
		// accounts.log_request_at（站长点「请求上传日志」的时间戳）。
		//
		// client_logs 是**新表**，schema.sql 在最开头已经建好了（全是
		// CREATE TABLE IF NOT EXISTS），所以这里只需要加列 + 记版本号
		//（与第 3、4、5、7、8、9、10、11、12 步同）。
		if err := s.addColumnIfMissing("accounts", "log_request_at", "INTEGER NOT NULL DEFAULT 0"); err != nil {
			return err
		}

		if _, err := s.db.Exec(
			`INSERT INTO schema_migrations (version, applied_at, note) VALUES (?, ?, ?)`,
			14, time.Now().Unix(), "accounts.log_request_at / client_logs",
		); err != nil {
			return fmt.Errorf("store: 写入 schema 版本失败：%w", err)
		}
	}

	if version < 16 {
		// plans.allowed_nodes / plans.blocked_nodes（1.3.26 套餐节点黑白名单）。
		//
		// 多行文本，一行一个节点名（也认逗号分隔），支持通配符。
		//   allowed_nodes 非空 = 白名单：该套餐只出现这些节点；
		//   blocked_nodes 非空 = 黑名单：这些节点从该套餐的配置里移除。
		// 两者同时配置时先白后黑（黑名单拥有最终否决权）。
		if err := s.addColumnIfMissing("plans", "allowed_nodes", "TEXT NOT NULL DEFAULT ''"); err != nil {
			return err
		}
		if err := s.addColumnIfMissing("plans", "blocked_nodes", "TEXT NOT NULL DEFAULT ''"); err != nil {
			return err
		}

		if _, err := s.db.Exec(
			`INSERT INTO schema_migrations (version, applied_at, note) VALUES (?, ?, ?)`,
			16, time.Now().Unix(), "plans.allowed_nodes / plans.blocked_nodes",
		); err != nil {
			return fmt.Errorf("store: 写入 schema 版本失败：%w", err)
		}
	}

	if version < 17 {
		// node_usage 表（1.3.26 节点使用排行）：按天累计每个节点被取配置选中的次数。
		if _, err := s.db.Exec(
			`CREATE TABLE IF NOT EXISTS node_usage (
				day          TEXT NOT NULL,
				node_name    TEXT NOT NULL,
				uses         INTEGER NOT NULL DEFAULT 0,
				last_used_at INTEGER NOT NULL,
				PRIMARY KEY (day, node_name)
			)`,
		); err != nil {
			return fmt.Errorf("store: 创建 node_usage 表失败：%w", err)
		}

		if _, err := s.db.Exec(
			`INSERT INTO schema_migrations (version, applied_at, note) VALUES (?, ?, ?)`,
			17, time.Now().Unix(), "node_usage 表",
		); err != nil {
			return fmt.Errorf("store: 写入 schema 版本失败：%w", err)
		}
	}
	if version < 18 {
		// app_stats 表（1.3.26 全局统计）：单行表，存连接计数。
		if _, err := s.db.Exec(
			`CREATE TABLE IF NOT EXISTS app_stats (
				id               INTEGER PRIMARY KEY CHECK (id = 1),
				total_connections  INTEGER NOT NULL DEFAULT 0,
				today_connections  INTEGER NOT NULL DEFAULT 0,
				today_date         TEXT NOT NULL DEFAULT ''
			)`,
		); err != nil {
			return fmt.Errorf("store: 初始化 app_stats 失败：%w", err)
		}

		if _, err := s.db.Exec(
			`INSERT INTO schema_migrations (version, applied_at, note) VALUES (?, ?, ?)`,
			18, time.Now().Unix(), "app_stats 表",
		); err != nil {
			return fmt.Errorf("store: 写入 schema 版本失败：%w", err)
		}
	}

	if version < 19 {
		// 外部开发者 API（2026-10-15）：三张新表由 schema.sql 建好，
		// 这里补 plans 上的三列（见 schema.sql 里 plans 那一段的说明）。
		//
		// ⚠️ SQLite 的 ADD COLUMN **不能带 CHECK 约束**（带约束会直接报错）。
		// schema.sql 里的 CHECK 只对新库生效；老库这三列没有约束。
		// 值域由写入路径把关（见 UpsertPlan 与后台的取值校验），
		// 所以这里不重建表去补约束 —— 那要搬整张 plans 表，风险远大于收益。
		for _, column := range []struct{ name, definition string }{
			{"api_quota_mode", "TEXT NOT NULL DEFAULT 'total'"},
			{"api_quota_period", "TEXT NOT NULL DEFAULT 'month'"},
			{"api_quota_limit", "INTEGER NOT NULL DEFAULT 0"},
		} {
			if err := s.addColumnIfMissing("plans", column.name, column.definition); err != nil {
				return err
			}
		}

		if _, err := s.db.Exec(
			`INSERT INTO schema_migrations (version, applied_at, note) VALUES (?, ?, ?)`,
			19, time.Now().Unix(), "api_keys / api_usage / api_call_log + plans.api_quota_*",
		); err != nil {
			return fmt.Errorf("store: 写入 schema 版本失败：%w", err)
		}
	}
	if version < 20 {
		// api_keys.source / plan_name：区分「站长手动发」与「随套餐发」。
		//
		// 为什么要分：撤销套餐时只该停掉 plan 那把 —— 手动发的那把是
		// 站长单独答应的，不该被一次「撤套餐」顺手停掉。
		for _, column := range []struct{ name, definition string }{
			{"source", "TEXT NOT NULL DEFAULT 'manual'"},
			{"plan_name", "TEXT NOT NULL DEFAULT ''"},
		} {
			if err := s.addColumnIfMissing("api_keys", column.name, column.definition); err != nil {
				return err
			}
		}

		if _, err := s.db.Exec(
			`INSERT INTO schema_migrations (version, applied_at, note) VALUES (?, ?, ?)`,
			20, time.Now().Unix(), "api_keys.source / plan_name",
		); err != nil {
			return fmt.Errorf("store: 写入 schema 版本失败：%w", err)
		}
	}
	if version < 21 {
		// plans.api_enabled：这档套餐**允不允许**用开发者 API。
		//
		// 与 api_quota_limit 是两件事：那个决定"随套餐发多少额度"，
		// 这个决定"这位用户到底能不能调 API"。站长要能明确关掉某一档的
		// API 资格（典型的是注册赠送的免费套餐：注册即得，不该白拿 API）。
		if err := s.addColumnIfMissing("plans", "api_enabled", "INTEGER NOT NULL DEFAULT 0"); err != nil {
			return err
		}

		// 回填：已经带 API 额度的套餐默认放行。
		//
		// 不回填的话，升级那一刻线上所有开发者会**同时**被 403 ——
		// 他们的套餐 api_enabled 会是新列的默认值 0，而站长什么都没改过。
		// 默认值 0 应当只约束"之后新建的套餐"（那才是我们想要的默认：
		// 不给 API），对已经在用的必须按现状继承。
		if _, err := s.db.Exec(
			`UPDATE plans SET api_enabled = 1 WHERE api_quota_limit > 0`,
		); err != nil {
			return fmt.Errorf("store: 回填 plans.api_enabled 失败：%w", err)
		}

		// 注册赠送的免费套餐**必须**回到"不允许"。
		//
		// 上面那条回填会把它一起打开（如果站长当初给免费套餐填过 API 额度），
		// 而免费套餐是注册即得的 —— 等于任何注册的人都能白拿 API。
		// 这条只能在这里兜：哪个模板是"免费套餐"只有 settings 知道。
		if _, err := s.db.Exec(
			`UPDATE plans SET api_enabled = 0
			  WHERE name = (SELECT value FROM settings WHERE key = 'free_plan')`,
		); err != nil {
			return fmt.Errorf("store: 关闭免费套餐的 API 开关失败：%w", err)
		}

		if _, err := s.db.Exec(
			`INSERT INTO schema_migrations (version, applied_at, note) VALUES (?, ?, ?)`,
			21, time.Now().Unix(), "plans.api_enabled",
		); err != nil {
			return fmt.Errorf("store: 写入 schema 版本失败：%w", err)
		}
	}
	if version < 22 {
		// 新增 upstream_cache 表：上游订阅正文的落盘副本。
		//
		// 这一步**没有 ALTER**，也不需要数据回填：ensureSchema 一进来就
		// 无条件执行整份 schema.sql，而建表语句写的是
		// `CREATE TABLE IF NOT EXISTS upstream_cache`，所以老库在这里
		// 已经自动多出这张空表了 —— 下面只要把版本号记上，
		// 否则每次启动都会重跑这个分支（现在是空操作，将来加东西就会重跑）。
		if _, err := s.db.Exec(
			`INSERT INTO schema_migrations (version, applied_at, note) VALUES (?, ?, ?)`,
			22, time.Now().Unix(), "upstream_cache",
		); err != nil {
			return fmt.Errorf("store: 写入 schema 版本失败：%w", err)
		}
	}
	if version < 23 {
		// ===========================================================================
		// plans 增加 price_cents / listed / sort_order —— 客户端「套餐」页的目录
		// ===========================================================================
		// 契约见 docs/套餐页-服务端套餐目录.md。三列都是 ADD COLUMN（非破坏性）：
		// 老库升级后取值全是 DEFAULT 0，语义正好是"还没上架、还没标价"——
		// 客户端一条都看不到，站长在后台勾上架才会上目录。
		//
		// 为什么不能只改 schema.sql：线上库是**已经存在**的，建表语句
		// 只对全新库生效（CREATE TABLE IF NOT EXISTS 不会改已有表）。
		//
		// 版本号说明：这一段是从主工程（R-045，原本记作 v15）反向移植过来的。
		// 主工程的 v15 与本树的 v15 是两件不同的事，所以这里必须排到
		// 本树现有最大版本 22 之后，不能沿用 15 —— 否则已经在 22 的库
		// 会永远跳过这一段，price_cents 列根本不会建出来。
		if err := s.addColumnIfMissing("plans", "price_cents", "INTEGER NOT NULL DEFAULT 0"); err != nil {
			return err
		}

		if err := s.addColumnIfMissing("plans", "listed", "INTEGER NOT NULL DEFAULT 0"); err != nil {
			return err
		}

		if err := s.addColumnIfMissing("plans", "sort_order", "INTEGER NOT NULL DEFAULT 0"); err != nil {
			return err
		}

		if _, err := s.db.Exec(
			`INSERT INTO schema_migrations (version, applied_at, note) VALUES (?, ?, ?)`,
			23, time.Now().Unix(), "plans.price_cents / listed / sort_order",
		); err != nil {
			return fmt.Errorf("store: 写入 schema 版本失败：%w", err)
		}
	}
	if version < 24 {
		// ===========================================================================
		// v24：account_plans.traffic_reset_at + online_peak_daily
		// ===========================================================================
		// 两件事：
		//
		//  1. 已分配的套餐要能定时清空已用流量（站长要按"买满一个月清一次"卖）。
		//     存的是**下一次重置的时刻**而不是"每月几号"：站长填的是一个具体日期，
		//     重置后顺延一个月 —— 如果存成"每月 1 号"，1 月 31 号买的人在 2 月就
		//     只剩 28 天，那是另一个商品。
		//
		//  2. 同时在线人数的**每日峰值**必须采样记录（见 schema.sql 里 online_peak_daily
		//     的说明：瞬时值无法事后反推）。建表那句在 schema.sql 里，
		//     CREATE TABLE IF NOT EXISTS 对老库同样生效，所以这里不重复写 DDL。
		if err := s.addColumnIfMissing("account_plans", "traffic_reset_at", "INTEGER NOT NULL DEFAULT 0"); err != nil {
			return err
		}

		// 套餐引用「节点筛选模板」。SQLite 的 ALTER TABLE 加不了带 REFERENCES
		// 的列，所以这里只能加裸 INTEGER —— 外键由应用层校验（保存套餐时
		// 会先确认模板存在），删模板时靠 DeleteNodeFilter 前后的引用检查。
		if err := s.addColumnIfMissing("plans", "node_filter_id", "INTEGER"); err != nil {
			return err
		}

		// 已分配的套餐也要能单独换筛选模板：站长常遇到"这个用户买的是
		// 香港专线套餐，但他那边只有日本节点能用" —— 逐用户改模板里的
		// 规则会影响同套餐的所有人，只能在这一条快照上覆盖。
		if err := s.addColumnIfMissing("account_plans", "node_filter_id", "INTEGER"); err != nil {
			return err
		}

		if _, err := s.db.Exec(
			`INSERT INTO schema_migrations (version, applied_at, note) VALUES (?, ?, ?)`,
			24, time.Now().Unix(), "account_plans.traffic_reset_at / online_peak_daily / plans.node_filter_id / node_filters",
		); err != nil {
			return fmt.Errorf("store: 写入 schema 版本失败：%w", err)
		}
	}
	if version < 28 {
		// 设备封禁留痕：devices.blocked_at / block_reason。
		//
		// 账号的封禁信息早就有了（accounts.ban_until + ban_reason），设备只有
		// 一个 status='blocked' —— 站长三个月后看到某台被封，完全想不起来原因。
		// 这两列就是补这个洞：谁、什么时候、为什么。
		//
		// 注意 blocked_at = 0 表示"没被封过"，不是"1970 年封的"。
		for _, column := range []struct{ name, ddl string }{
			{"devices", "blocked_at INTEGER NOT NULL DEFAULT 0"},
			{"devices", "block_reason TEXT NOT NULL DEFAULT ''"},
		} {
			parts := strings.SplitN(column.ddl, " ", 2)
			if err := s.addColumnIfMissing(column.name, parts[0], parts[1]); err != nil {
				return err
			}
		}

		if _, err := s.db.Exec(`INSERT INTO schema_migrations (version, applied_at, note)
			VALUES (?, ?, ?)`, 28, time.Now().Unix(), "devices.blocked_at / block_reason"); err != nil {
			return fmt.Errorf("store: 记录迁移 28 失败：%w", err)
		}
	}

	if version < 27 {
		// 支付订单表（payment_orders）由 schema.sql 的 CREATE TABLE IF NOT EXISTS 建，
		// 这里只记账 —— 老库执行完 schema.sql 就已经有这张表了。
		//
		// 记这一笔的意义：以后要给 payment_orders 补列时，必须新开版本号。
		// v24 踩过一次：往已记账的分支里追加 DDL，库不会重新进去执行。
		if _, err := s.db.Exec(`INSERT INTO schema_migrations (version, applied_at, note)
			VALUES (?, ?, ?)`, 27, time.Now().Unix(), "支付订单表 payment_orders"); err != nil {
			return fmt.Errorf("store: 记录迁移 27 失败：%w", err)
		}
	}

	if version < 26 {
		// 流量自动重置：套餐级规则 + 分配时快照。
		//
		// 之前只有 account_plans.traffic_reset_at（下一次归零的时刻），
		// 那是**已算好**的结果，没有规则本身 —— 重置完就不知道下一次
		// 该按什么算（每月 5 号？每 7 天？每天？）。所以规则要单独存。
		for _, column := range []struct{ name, ddl string }{
			{"plans", "reset_mode TEXT NOT NULL DEFAULT 'none'"},
			{"plans", "reset_day INTEGER NOT NULL DEFAULT 0"},
			{"plans", "reset_interval_days INTEGER NOT NULL DEFAULT 0"},
			{"account_plans", "reset_mode TEXT NOT NULL DEFAULT 'none'"},
			{"account_plans", "reset_day INTEGER NOT NULL DEFAULT 0"},
			{"account_plans", "reset_interval_days INTEGER NOT NULL DEFAULT 0"},
		} {
			parts := strings.SplitN(column.ddl, " ", 2)
			if err := s.addColumnIfMissing(column.name, parts[0], parts[1]); err != nil {
				return err
			}
		}

		if _, err := s.db.Exec(`INSERT INTO schema_migrations (version, applied_at, note)
			VALUES (?, ?, ?)`, 26, time.Now().Unix(), "流量重置规则 reset_mode / reset_day / reset_interval_days"); err != nil {
			return fmt.Errorf("store: 记录迁移 26 失败：%w", err)
		}
	}

	if version < 25 {
		// ===========================================================================
		// v25：把 v24 里后来追加的两列真的加上
		// ===========================================================================
		// v24 最早一版只带 traffic_reset_at 与 online_peak_daily，node_filter_id
		// 是后来补进同一个分支的。已经记到 24 的库不会再进 v24，于是这两列
		// 永远加不上 —— 症状是 /node-filters 一打开就 500（SELECT node_filter_id
		// 报 no such column），而 schema_migrations 看着一切正常。
		//
		// addColumnIfMissing 幂等：从更早版本一路升上来的库会在 v24 里加一次、
		// 在 v25 里跳过，两条路径都收敛到同一形状。
		if err := s.addColumnIfMissing("plans", "node_filter_id", "INTEGER"); err != nil {
			return err
		}

		if err := s.addColumnIfMissing("account_plans", "node_filter_id", "INTEGER"); err != nil {
			return err
		}

		// 规则表的索引：schema.sql 里已带 IF NOT EXISTS，这里给老库再保证一次。
		if _, err := s.db.Exec(
			`CREATE INDEX IF NOT EXISTS idx_node_filter_rules_filter ON node_filter_rules (filter_id, upstream_id, sort_order)`,
		); err != nil {
			return fmt.Errorf("store: 创建 node_filter_rules 索引失败：%w", err)
		}

		if _, err := s.db.Exec(
			`INSERT INTO schema_migrations (version, applied_at, note) VALUES (?, ?, ?)`,
			25, time.Now().Unix(), "plans.node_filter_id / account_plans.node_filter_id",
		); err != nil {
			return fmt.Errorf("store: 写入 schema 版本失败：%w", err)
		}
	}
	return nil
}

// 建表语句是 schema.sql 里的那一份的**副本**。复制过来是因为 SQLite 迁移
// 只能这么写（见调用点的说明），但副本会漂移 —— 所以下面这段与
// schema.sql 里 email_codes 的列定义必须保持一致，改一边就要改另一边。
// schema_test.go 里的 TestSchemaApplies 会保证新库那条路径仍然可用。
func (s *Store) rebuildEmailCodesForRegisterPurpose() error {
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("store: 开始重建 email_codes 的事务失败：%w", err)
	}

	defer func() {
		// 回滚失败无关紧要（说明已经提交了），但漏掉 rollback 会在
		// 出错路径上一直占着写锁。
		_ = tx.Rollback()
	}()

	statements := []string{
		`CREATE TABLE email_codes_rebuilt (
			id          INTEGER PRIMARY KEY AUTOINCREMENT,
			email       TEXT NOT NULL,
			purpose     TEXT NOT NULL CHECK (purpose IN ('login', 'reset', 'register')),
			code_hash   TEXT NOT NULL,
			attempts    INTEGER NOT NULL DEFAULT 0,
			created_at  INTEGER NOT NULL,
			expires_at  INTEGER NOT NULL,
			consumed_at INTEGER,
			ip          TEXT NOT NULL DEFAULT ''
		)`,

		// 显式列出列名而不是 `SELECT *`：列顺序一旦变化，`SELECT *`
		// 会把值装进错误的列里，而且**不会报错**（类型都是兼容的）。
		`INSERT INTO email_codes_rebuilt
			(id, email, purpose, code_hash, attempts, created_at, expires_at, consumed_at, ip)
		 SELECT id, email, purpose, code_hash, attempts, created_at, expires_at, consumed_at, ip
		 FROM email_codes`,

		`DROP TABLE email_codes`,
		`ALTER TABLE email_codes_rebuilt RENAME TO email_codes`,

		// 索引跟着旧表一起被 DROP 掉了，这里重建。
		`CREATE INDEX IF NOT EXISTS idx_email_codes_lookup
			ON email_codes(email, purpose, created_at)`,
		`CREATE INDEX IF NOT EXISTS idx_email_codes_expires ON email_codes(expires_at)`,
	}

	for _, statement := range statements {
		if _, err := tx.Exec(statement); err != nil {
			return fmt.Errorf("store: 重建 email_codes 失败（语句：%.40s…）：%w", statement, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: 提交 email_codes 重建失败：%w", err)
	}

	return nil
}

// addColumnIfMissing 给表加一列，已经有就跳过。
//
// 为什么需要"已经有就跳过"：全新库是用**当前**的 schema.sql 建的，
// 里面已经有这一列了。而升级上来的库没有。两条路径都要能走通，
// 所以不能无条件 ALTER —— 那会在新库上报 "duplicate column name"。
func (s *Store) addColumnIfMissing(table, column, definition string) error {
	var count int
	if err := s.db.QueryRow(
		`SELECT COUNT(*) FROM pragma_table_info(?) WHERE name = ?`, table, column,
	).Scan(&count); err != nil {
		return fmt.Errorf("store: 检查 %s.%s 失败：%w", table, column, err)
	}

	if count > 0 {
		return nil
	}

	// 表名与列名来自本文件里写死的常量，不涉及注入
	// （SQLite 也不支持把标识符当参数绑定）。
	statement := fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s %s", table, column, definition)
	if _, err := s.db.Exec(statement); err != nil {
		return fmt.Errorf("store: 为 %s 添加 %s 失败：%w", table, column, err)
	}

	return nil
}

func mustReadSchema() []byte {
	raw, err := schemaFS.ReadFile("schema.sql")
	if err != nil {
		panic("store: schema.sql 没有被打进二进制：" + err.Error())
	}

	return raw
}

// loadOrCreateMasterKey 读取或生成 master.key。
func loadOrCreateMasterKey(dbPath string) ([]byte, string, error) {
	keyPath := filepath.Join(filepath.Dir(dbPath), "master.key")

	raw, err := os.ReadFile(keyPath)
	if err == nil {
		encoded := strings.TrimSpace(string(raw))
		key, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil || len(key) != 32 {
			return nil, "", fmt.Errorf(
				"store: %s 内容不合法（应为 base64 的 32 字节）。\n"+
					"如果这是从备份恢复的，请把对应的 master.key 一起恢复 —— "+
					"换了密钥就解不开已加密的上游地址", keyPath,
			)
		}

		return key, encoded, nil
	}

	if !os.IsNotExist(err) {
		return nil, "", fmt.Errorf("store: 无法读取 %s：%w", keyPath, err)
	}

	key := make([]byte, 32)
	if _, err := io.ReadFull(rand.Reader, key); err != nil {
		return nil, "", fmt.Errorf("store: 无法生成密钥：%w", err)
	}
	encoded := base64.StdEncoding.EncodeToString(key)

	if err := os.WriteFile(keyPath, []byte(encoded+"\n"), 0600); err != nil {
		return nil, "", fmt.Errorf("store: 无法写入 %s：%w", keyPath, err)
	}

	return key, encoded, nil
}

/* ------------------------------------------------------------------ 字段加密 */

// SealField 加密一个敏感字段。空字符串原样返回（表示"没有值"）。
//
// 格式与现有 PHP 面板的 legacycrypto 一致（v1:iv:tag:ct），
// 这样迁移前后的数据形态统一，出问题时可以用同一套工具排查。
func (s *Store) SealField(plaintext string) (string, error) {
	if plaintext == "" {
		return "", nil
	}

	block, err := aes.NewCipher(s.key)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}

	iv := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, iv); err != nil {
		return "", err
	}

	sealed := gcm.Seal(nil, iv, []byte(plaintext), nil)
	tag := sealed[len(sealed)-gcm.Overhead():]
	ciphertext := sealed[:len(sealed)-gcm.Overhead()]

	return strings.Join([]string{
		"v1",
		base64.StdEncoding.EncodeToString(iv),
		base64.StdEncoding.EncodeToString(tag),
		base64.StdEncoding.EncodeToString(ciphertext),
	}, ":"), nil
}

// OpenField 解密一个敏感字段。
func (s *Store) OpenField(payload string) (string, error) {
	if payload == "" {
		return "", nil
	}

	parts := strings.SplitN(payload, ":", 4)
	if len(parts) != 4 || parts[0] != "v1" {
		return "", errors.New("store: 密文格式不正确")
	}

	iv, err := base64.StdEncoding.DecodeString(parts[1])
	if err != nil {
		return "", errors.New("store: 密文 iv 不合法")
	}
	tag, err := base64.StdEncoding.DecodeString(parts[2])
	if err != nil {
		return "", errors.New("store: 密文 tag 不合法")
	}
	ciphertext, err := base64.StdEncoding.DecodeString(parts[3])
	if err != nil {
		return "", errors.New("store: 密文内容不合法")
	}

	block, err := aes.NewCipher(s.key)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}

	sealed := make([]byte, 0, len(ciphertext)+len(tag))
	sealed = append(sealed, ciphertext...)
	sealed = append(sealed, tag...)

	plaintext, err := gcm.Open(nil, iv, sealed, nil)
	if err != nil {
		return "", errors.New("store: 解密失败（master.key 不匹配或数据已损坏）")
	}

	return string(plaintext), nil
}

/* ------------------------------------------------------------------ 模型 */

// Upstream 是上游订阅源。URL 以密文形式落库。
type Upstream struct {
	ID            int64
	Name          string
	URL           string // 明文，仅在读写边界出现
	UserAgent     string
	Note          string
	Enabled       bool
	ServiceStatus string
	NodeOverrides string
	CreatedAt     int64
	UpdatedAt     int64
	// URLDecryptError 记录"密文解不开"这件事。
	//
	// 为什么不让查询直接返回错误：master.key 不匹配时**所有**上游都解不开，
	// 而用户至少应该能看到"有这些上游、但是密钥不对"，而不是一个空白页面。
	// 出配置时会明确报"这个上游不可用"，比整个面板打不开好得多。
	URLDecryptError error
}

// RewriteProfile 是节点改写档案（套餐与订阅共用的那份配置）。
type RewriteProfile struct {
	ID              int64
	Name            string
	Note            string
	NodeSources     string
	GroupRenames    string
	DeletedGroups   string
	ExcludedProxies string
	NodeNameRules   string
	NodeNamePrefix  string
	NodeNameSuffix  string
	ServerRewrites  string
	RewriteSNI      bool
	ShowTrafficNode bool
	ShowExpireNode  bool
	UserAgent       string
	CreatedAt       int64
	UpdatedAt       int64
}

// Plan 是套餐模板。
type Plan struct {
	ID                int64
	Name              string
	Title             string
	ServiceStatus     string
	DurationDays      int
	DeviceLimit       int
	TrafficLimitBytes int64

	// ---- 套餐目录（客户端「套餐」页）----
	//
	// 契约见 docs/套餐页-服务端套餐目录.md。这三个字段的语义：
	//
	//	PriceCents  价格（**分**）。0 = 不标价，客户端显示「联系客服询价」
	//	Listed      是否上架到客户端。默认 false = 后台建了但客户端看不到
	//	SortOrder   排序，小的在前；相同按 id 升序
	//
	// 为什么价格用整数分而不是 float64：元为单位的浮点数在
	// "9.9 * 100" 这类换算上会出现 989.9999…，取整后变成 989 分 =
	// ¥9.89，用户看到的价签与站长填的不是同一个数。
	PriceCents int64
	Listed     bool
	SortOrder  int

	RewriteProfileID *int64
	// NodeFilterID 引用一份「节点筛选模板」（见 node_filters.go）。
	//
	// 与下面的 AllowedNodes/BlockedNodes 分工：
	//
	//	AllowedNodes/BlockedNodes  这份套餐自己的名单，所有上游通用
	//	NodeFilterID               按上游分别筛（A 上游留香港、B 上游留日本）
	//
	// 出配置时先套模板里与当前上游匹配的规则，再套这两列。
	NodeFilterID *int64
	// 流量自动重置规则（见 NextResetAt）。none / daily / monthly / interval。
	// monthly 用 ResetDay（1..28），interval 用 ResetIntervalDays。
	ResetMode         string
	ResetDay          int
	ResetIntervalDays int
	// AllowedNodes / BlockedNodes 是套餐级的节点黑白名单（1.3.26）。
	// 多行文本，一行一个节点名（支持通配符）。白名单非空 = 该套餐的配置里
	// 只出现这些节点；黑名单 = 这些节点被移除。均为**模板级**配置，
	// 出配置时实时读取模板 —— 改了立即生效，不需要同步到已分配用户。
	AllowedNodes string
	BlockedNodes string

	// ---- 套餐附带的 API 配额（0 = 不带 API） ----
	//
	// 见 api_keys 那一节的说明：API 次数属于"买了就有"的权益，
	// 让站长每发一次套餐还要记得手动补一把 Key，迟早会漏。
	APIQuotaMode   string
	APIQuotaPeriod string
	APIQuotaLimit  int64

	// APIEnabled 是"这档套餐允不允许用 API"的**总开关**（默认不允许）。
	//
	// 与 APIQuotaLimit 分开的理由：额度管"随套餐发的那把 Key 能用多少次"，
	// 而这个是"这位用户到底能不能调 API"。站长要能对某一档套餐明确地说
	// "不给 API"——注册赠送的免费套餐就是典型：注册即得，不该顺带白拿。
	// 鉴权时按它判定（见 cncp.AuthenticateAPIKey），所以它是**实时读模板**的，
	// 站长改一下，用户下一次调用就生效。
	APIEnabled bool

	CreatedAt int64
	UpdatedAt int64
}

// Account 是用户账号。
type Account struct {
	AccountID    string
	Email        string
	QQ           string
	Name         string
	PasswordHash string
	Status       string
	RegisteredIP string
	ReviewNote   string
	ReviewedAt   *int64
	// LogEnabled 是站长在后台按账号开的"允许客户端把诊断日志落盘"。
	//
	// 默认 false = 正式包不写日志。见 schema.sql 里这一列的说明：
	// 这是**授权**（站长说了算），不是"设备有没有登录过"。
	LogEnabled bool
	// LogRequestAt 是站长点「请求上传日志」的时间（0 = 没有待处理的请求）。
	// 客户端下次 /account 同步时看到它就会把日志传上来。
	LogRequestAt int64
	CreatedAt    int64
	UpdatedAt    int64
	LastLoginAt  *int64
}

// ClientLog 是一台设备上传过来的诊断日志（每台设备只留最新一份）。
type ClientLog struct {
	AccountID     string
	DeviceID      string
	Platform      string
	ClientVersion string
	DeviceName    string
	SizeBytes     int64
	// Content 只在按设备取单条时填充（列表页不需要把几百 KB 的正文全捞出来）。
	Content   string
	UpdatedAt int64
}

// AccountPlan 是已分配给账号的套餐（**快照**，不是对 Plan 的引用）。
type AccountPlan struct {
	ID        int64
	AccountID string
	GrantID   string
	PlanID    int
	// FromPlanTemplate 指明 PlanID 指的是 plans 表里的一条套餐模板。
	//
	// 为什么需要这个标志：现有数据里"用户的一条套餐"有两个来源 ——
	// 站长分配的 grant（对应套餐模板），或属于该账号的订阅（**没有**模板）。
	// 两者的 plan_id 含义完全不同：前者的数字是 plans.id，
	// 后者的数字是 subscriptions.id。不做区分就会把订阅 id 写进
	// 指向 plans 的外键，直接违反约束。
	FromPlanTemplate  bool
	Title             string
	PlanName          string
	ServiceStatus     string
	ExpiresAt         int64
	DeviceLimit       int
	TrafficLimitBytes int64
	LastUsedBytes     int64
	// TrafficResetAt 是**下一次**把 LastUsedBytes 归零的时刻（Unix 秒）。
	// 0 表示不重置 —— 一次买断的套餐就是这种，站长不给它填日期即可。
	//
	// 为什么不存"每月几号"：站长填的是一个具体日期（"从今天起一个月后清一次"），
	// 存成"每月 1 号"会让 1 月 31 号买的人在 2 月只剩 28 天。
	TrafficResetAt   int64
	// 分配时快照下来的重置规则，重置任务靠它算下一次（见 NextResetAt）。
	// 只存 TrafficResetAt 不够：归零之后就没有依据判断"下一次是什么时候"。
	ResetMode         string
	ResetDay          int
	ResetIntervalDays int
	RewriteProfileID *int64
	// NodeFilterID 是这条套餐用的「节点筛选模板」（按上游分别筛）。
	// 分配时从套餐模板快照下来，之后改模板不影响已分配的 —— 与
	// RewriteProfileID 同一条规矩：用户买到的是什么，就一直是什么。
	NodeFilterID *int64
	UpstreamID   *int64
	UpstreamURL       string
	RevokedAt         *int64
	CreatedAt         int64
	// UpstreamURLError 记录"套餐自带的地址密文解不开"。
	// 理由同 Upstream.URLDecryptError：不让单个坏数据毁掉整个列表。
	UpstreamURLError error
}

// PublicLink 是公开订阅链接。
type PublicLink struct {
	ID                 int64
	Slug               string
	Title              string
	Enabled            bool
	ServiceStatus      string
	DeviceLimit        int
	TrafficLimitBytes  int64
	ExpiresAt          *int64
	AccessPasswordHash string
	SetupTokenHash     string
	SetupTokenExpires  *int64
	// OwnerAccountID 是这条链接的归属账号（空串表示未知）。
	// 一次性设密链接靠它知道"给谁设密码"。
	OwnerAccountID   string
	UpstreamID       *int64
	UpstreamURL      string
	RewriteProfileID *int64
	CreatedAt        int64
	UpdatedAt        int64
}

// Device 是一台客户端设备。
type Device struct {
	DeviceID    string
	AccountID   string
	KeyID       string
	PublicKey   string
	Name        string
	Platform    string
	Status      string
	CreatedAt   int64
	LastSeenAt  int64
	LastSeenIP  string
	ActivatedAt *int64
	// BlockedAt / BlockReason 是封禁留痕（0 / 空串 = 没被封过）。
	//
	// 设备封禁本身没有到期时间，这两列只用来回答「什么时候、因为什么」——
	// 站长三个月后看到某台被封，靠这两列才想得起来当时的判断。
	BlockedAt   int64
	BlockReason string
}

// Session 是客户端会话。TokenHash 是明文令牌的 SHA-256 hex。
type Session struct {
	TokenHash  string
	AccountID  string
	DeviceID   string
	CreatedAt  int64
	ExpiresAt  int64
	LastUsedAt int64
}

// UpstreamUsage 是上游用量基线。
type UpstreamUsage struct {
	UpstreamID     int64
	DeviceID       string
	BaselineBytes  int64
	LastTotalBytes int64
	LastUsedBytes  int64
	LastSeenAt     int64
}

// ClientReport 是客户端错误上报。
type ClientReport struct {
	// ID 是自增主键。按账号查明细时按它倒序，保证同一秒内的多条也有稳定顺序。
	ID            int64
	AccountID     string
	DeviceID      string
	Platform      string
	ClientVersion string
	Stage         string
	Message       string
	IP            string
	CreatedAt     int64
}

// Admin 是管理员。
type Admin struct {
	ID           int64
	Username     string
	PasswordHash string
	NeedsRehash  bool
	CreatedAt    int64
	LastLoginAt  *int64
	LastLoginIP  string
}

// AllAdmins 返回全部管理员账号（按 id 升序）。
func (s *Store) AllAdmins() ([]Admin, error) {
	rows, err := s.db.Query(
		`SELECT id, username, password_hash, needs_rehash, created_at,
		        last_login_at, last_login_ip
		 FROM admins ORDER BY id ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var admins []Admin
	for rows.Next() {
		var admin Admin
		var lastLogin sql.NullInt64

		if err := rows.Scan(
			&admin.ID, &admin.Username, &admin.PasswordHash, &admin.NeedsRehash,
			&admin.CreatedAt, &lastLogin, &admin.LastLoginIP,
		); err != nil {
			return nil, err
		}

		if lastLogin.Valid {
			admin.LastLoginAt = &lastLogin.Int64
		}

		admins = append(admins, admin)
	}

	return admins, rows.Err()
}

/* ------------------------------------------------------------------ 设置 */

// SetSetting 写入一条设置。
func (s *Store) SetSetting(key, value, visibility string) error {
	if visibility == "" {
		visibility = "public"
	}

	_, err := s.db.Exec(
		`INSERT INTO settings (key, value, visibility, updated_at) VALUES (?, ?, ?, ?)
		 ON CONFLICT(key) DO UPDATE SET value = excluded.value,
		                               visibility = excluded.visibility,
		                               updated_at = excluded.updated_at`,
		key, value, visibility, time.Now().Unix(),
	)

	return err
}

// Setting 读取一条设置，不存在时返回 fallback。
// Dir 返回数据库所在的目录。
//
// 用途：放"跟着这个实例走"的文件（目前只有站长上传的背景图）。
// 为什么不做成配置项：数据目录就是数据库所在的地方，两者分开没有好处 ——
// 备份时是同一个目录、权限也是同一套。
func (s *Store) Dir() string { return filepath.Dir(s.path) }

func (s *Store) Setting(key, fallback string) string {
	var value string
	err := s.db.QueryRow(`SELECT value FROM settings WHERE key = ?`, key).Scan(&value)
	if err != nil {
		return fallback
	}

	return value
}

// PlatformDownloadURLs 返回 (Windows, 安卓) 两个平台的客户端下载地址。
//
// ===========================================================================
// 为什么这个规则放在 store 而不是各调用方自己拼
// ===========================================================================
// 用它的地方有三处：客户端拿的 meta、管理后台的设置页、管理后台的用户管理页。
// 三处各写一份"空就回退到旧的 client_download_url"必然会漏掉一处，
// 而漏掉的表现是"设置页显示的是旧地址、客户端用的却是新的"这类鬼故事。
//
// Windows 那条回退到旧键的原因：拆开之前只有 `client_download_url`，
// 而那时它服务的全是 Windows 用户。不回退的话线上已填的地址会突然失效。
//
// 安卓那条**不回退**：旧地址指向的是 Windows 包，塞给安卓用户只会让他
// 下到一个打不开的 exe —— 比"没配地址"更糟（没配时客户端会明确提示联系客服）。
func (s *Store) PlatformDownloadURLs() (string, string) {
	windows := strings.TrimSpace(s.Setting("windows_download_url", ""))
	if windows == "" {
		windows = strings.TrimSpace(s.Setting("client_download_url", ""))
	}

	return windows, strings.TrimSpace(s.Setting("android_download_url", ""))
}

/* ------------------------------------------------------------------ 写入方法 */

// CountAdmins 返回管理员数量。
func (s *Store) CountAdmins() (int, error) {
	var count int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM admins`).Scan(&count)

	return count, err
}

// AdminByUsername 按用户名查找管理员。
func (s *Store) AdminByUsername(username string) (*Admin, error) {
	var admin Admin
	var lastLogin sql.NullInt64

	err := s.db.QueryRow(
		`SELECT id, username, password_hash, needs_rehash, created_at, last_login_at, last_login_ip
		 FROM admins WHERE username = ?`, username,
	).Scan(&admin.ID, &admin.Username, &admin.PasswordHash, &admin.NeedsRehash,
		&admin.CreatedAt, &lastLogin, &admin.LastLoginIP)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}

	if lastLogin.Valid {
		admin.LastLoginAt = &lastLogin.Int64
	}

	return &admin, nil
}

// CreateAdmin 创建管理员。
//
// ⚠️ 这里**只有一个用户名参数**，是有意的。
//
// 早先的签名是 `CreateAdmin(username, hash, adminPath)`，而 adminPath
// 非空时会**覆盖** username —— 于是"传了 username 却存进去 adminPath"。
// 那个签名把我自己都绕进去了：写后台的测试时用 username 登录，一直 401，
// 排查了一阵才发现真实用户名是 adminPath。
//
// 现有面板把「后台路径」既当入口路径又当用户名，迁移时沿用这一点即可 ——
// 但那应该是**调用方的选择**，不该藏在函数内部当副作用。
func (s *Store) CreateAdmin(username, passwordHash string) error {
	username = strings.TrimSpace(username)
	if username == "" {
		username = "admin"
	}

	_, err := s.db.Exec(
		`INSERT INTO admins (username, password_hash, created_at) VALUES (?, ?, ?)
		 ON CONFLICT(username) DO UPDATE SET password_hash = excluded.password_hash`,
		username, passwordHash, time.Now().Unix(),
	)

	return err
}

// UpsertUpstream 写入或更新一条上游。URL 会被加密后落库。
func (s *Store) UpsertUpstream(upstream Upstream) error {
	encrypted, err := s.SealField(upstream.URL)
	if err != nil {
		return err
	}

	now := time.Now().Unix()
	if upstream.CreatedAt == 0 {
		upstream.CreatedAt = now
	}
	if upstream.UpdatedAt == 0 {
		upstream.UpdatedAt = upstream.CreatedAt
	}
	if upstream.NodeOverrides == "" {
		upstream.NodeOverrides = "[]"
	}
	if upstream.ServiceStatus == "" {
		upstream.ServiceStatus = "normal"
	}

	// id == 0 → 让 SQLite 自增，理由同 UpsertPlan / UpsertPublicLink。
	//
	// 现有调用方都会显式给 id（迁移沿用旧 id，adminAddUpstream 自己算 nextID），
	// 所以这条分支目前**走不到**。留着是因为"显式写 0 会被存成 rowid 0，
	// 而下一条 id=0 的记录会把它覆盖"这个坑太隐蔽 ——
	// 上面两条路径都已经栽过一次，不该指望第三个调用方记得。
	if upstream.ID == 0 {
		_, err = s.db.Exec(
			`INSERT INTO upstreams (name, url_enc, user_agent, note, enabled, service_status, node_overrides, created_at, updated_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			upstream.Name, encrypted, upstream.UserAgent, upstream.Note,
			boolToInt(upstream.Enabled), upstream.ServiceStatus, upstream.NodeOverrides,
			upstream.CreatedAt, upstream.UpdatedAt,
		)

		return err
	}

	_, err = s.db.Exec(
		`INSERT INTO upstreams (id, name, url_enc, user_agent, note, enabled, service_status, node_overrides, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(id) DO UPDATE SET name = excluded.name,
		                               url_enc = excluded.url_enc,
		                               user_agent = excluded.user_agent,
		                               note = excluded.note,
		                               enabled = excluded.enabled,
		                               service_status = excluded.service_status,
		                               node_overrides = excluded.node_overrides,
		                               updated_at = excluded.updated_at`,
		upstream.ID, upstream.Name, encrypted, upstream.UserAgent, upstream.Note,
		boolToInt(upstream.Enabled), upstream.ServiceStatus, upstream.NodeOverrides,
		upstream.CreatedAt, upstream.UpdatedAt,
	)

	return err
}

// CreateRewriteProfile 新建一份改写档案，返回其 id。
func (s *Store) CreateRewriteProfile(profile RewriteProfile) (int64, error) {
	now := time.Now().Unix()
	if profile.CreatedAt == 0 {
		profile.CreatedAt = now
	}
	if profile.UpdatedAt == 0 {
		profile.UpdatedAt = profile.CreatedAt
	}
	profile.NodeSources = defaultJSON(profile.NodeSources, "[]")
	profile.GroupRenames = defaultJSON(profile.GroupRenames, "{}")
	profile.DeletedGroups = defaultJSON(profile.DeletedGroups, "[]")
	profile.ExcludedProxies = defaultJSON(profile.ExcludedProxies, "[]")
	profile.NodeNameRules = defaultJSON(profile.NodeNameRules, "[]")
	profile.ServerRewrites = defaultJSON(profile.ServerRewrites, "[]")

	// 名称唯一。重名时加后缀而不是覆盖 —— 覆盖会把别的套餐的改写配置改掉。
	name := profile.Name
	for attempt := 2; attempt < 100; attempt++ {
		var id int64
		err := s.db.QueryRow(
			`INSERT INTO rewrite_profiles
			   (name, note, node_sources, group_renames, deleted_groups, excluded_proxies,
			    node_name_rules, node_name_prefix, node_name_suffix, server_rewrites,
			    rewrite_sni, show_traffic_node, show_expire_node, user_agent, created_at, updated_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			 RETURNING id`,
			name, profile.Note, profile.NodeSources, profile.GroupRenames, profile.DeletedGroups,
			profile.ExcludedProxies, profile.NodeNameRules, profile.NodeNamePrefix,
			profile.NodeNameSuffix, profile.ServerRewrites,
			boolToInt(profile.RewriteSNI), boolToInt(profile.ShowTrafficNode),
			boolToInt(profile.ShowExpireNode), profile.UserAgent,
			profile.CreatedAt, profile.UpdatedAt,
		).Scan(&id)
		if err == nil {
			return id, nil
		}
		if !isUniqueViolation(err) {
			return 0, err
		}

		name = fmt.Sprintf("%s (%d)", profile.Name, attempt)
	}

	return 0, errors.New("store: 无法生成唯一的改写档案名")
}

// UpdateRewriteProfile 就地更新一份已存在的改写档案。
//
// 与 CreateRewriteProfile 分开而不是合成一个 upsert：那份实现的
// "重名就加后缀"逻辑是给**新建**用的，用在更新上会把一次改名
// 变成"多出一份新档案 + 旧档案留着"，而引用旧档案的套餐
// 从此不再跟随改动。
func (s *Store) UpdateRewriteProfile(profile RewriteProfile) error {
	if profile.ID <= 0 {
		return errors.New("store: 更新改写档案需要有效的 id")
	}

	now := time.Now().Unix()
	if profile.UpdatedAt == 0 {
		profile.UpdatedAt = now
	}

	profile.NodeSources = defaultJSON(profile.NodeSources, "[]")
	profile.GroupRenames = defaultJSON(profile.GroupRenames, "{}")
	profile.DeletedGroups = defaultJSON(profile.DeletedGroups, "[]")
	profile.ExcludedProxies = defaultJSON(profile.ExcludedProxies, "[]")
	profile.NodeNameRules = defaultJSON(profile.NodeNameRules, "[]")
	profile.ServerRewrites = defaultJSON(profile.ServerRewrites, "[]")

	result, err := s.db.Exec(
		`UPDATE rewrite_profiles SET
		   name = ?, note = ?, node_sources = ?, group_renames = ?, deleted_groups = ?,
		   excluded_proxies = ?, node_name_rules = ?, node_name_prefix = ?,
		   node_name_suffix = ?, server_rewrites = ?, rewrite_sni = ?,
		   show_traffic_node = ?, show_expire_node = ?, user_agent = ?, updated_at = ?
		 WHERE id = ?`,
		profile.Name, profile.Note, profile.NodeSources, profile.GroupRenames,
		profile.DeletedGroups, profile.ExcludedProxies, profile.NodeNameRules,
		profile.NodeNamePrefix, profile.NodeNameSuffix, profile.ServerRewrites,
		boolToInt(profile.RewriteSNI), boolToInt(profile.ShowTrafficNode),
		boolToInt(profile.ShowExpireNode), profile.UserAgent, profile.UpdatedAt,
		profile.ID,
	)
	if err != nil {
		return err
	}

	affected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return ErrNotFound
	}

	return nil
}

// AllAccounts 返回全部账号（按账号 ID 升序）。
//
// 给"按 QQ 反查账号"这类调用用 —— 账号数量是几十个量级，
// 为它单独加一个 QQ 索引不值得，直接遍历更简单也更不容易写错。
func (s *Store) AllAccounts() ([]Account, error) {
	rows, err := s.db.Query(
		`SELECT account_id, email, qq, password_hash, status, registered_ip,
		        log_enabled, log_request_at, created_at, updated_at, last_login_at
		 FROM accounts ORDER BY account_id ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var accounts []Account
	for rows.Next() {
		var account Account
		var lastLogin sql.NullInt64

		if err := rows.Scan(
			&account.AccountID, &account.Email, &account.QQ, &account.PasswordHash,
			&account.Status, &account.RegisteredIP,
			&account.LogEnabled, &account.LogRequestAt, &account.CreatedAt,
			&account.UpdatedAt, &lastLogin,
		); err != nil {
			return nil, err
		}

		if lastLogin.Valid {
			account.LastLoginAt = &lastLogin.Int64
		}

		accounts = append(accounts, account)
	}

	return accounts, rows.Err()
}

// UpsertPlan 写入或更新套餐模板。
//
// ⚠️ id=0 表示"新建，请数据库分配 id"，此时**不能把 0 写进 id 列**：
// SQLite 的 INTEGER PRIMARY KEY 只在值是 NULL 时自增，显式写 0 会真的存成 0。
// 后果不只是"id 是 0"—— account_plans.plan_id 的外键因此指向一个不存在的模板，
// 服务端的 `plan_id > 0` 判断也会把关联写成 NULL，于是**套餐与模板的关联
// 整个断掉**，而用户那边完全看不出来。
//
// 这条是管理命令的测试逼出来的：plan-create 建出来的模板 id 一直是 0。
func (s *Store) UpsertPlan(plan Plan) error {
	now := time.Now().Unix()
	if plan.CreatedAt == 0 {
		plan.CreatedAt = now
	}
	if plan.UpdatedAt == 0 {
		plan.UpdatedAt = plan.CreatedAt
	}
	if plan.ServiceStatus == "" {
		plan.ServiceStatus = "normal"
	}
	if plan.DurationDays == 0 {
		plan.DurationDays = 30
	}

	// 空串不能直接写库：reset_mode 有 CHECK 约束，只认
	// none/daily/monthly/interval 四个值。零值的 Plan{} 一路进来的场景
	// （测试、命令行、早期调用方）都该按"不自动重置"处理，
	// 而不是让整条 INSERT 撞约束失败。
	if plan.ResetMode == "" {
		plan.ResetMode = ResetModeNone
	}

	if plan.ID == 0 {
		// 新建：不带 id 列，让 SQLite 自增
		_, err := s.db.Exec(
			`INSERT INTO plans (name, title, service_status, duration_days, device_limit, traffic_limit_bytes,
			                    price_cents, listed, sort_order, rewrite_profile_id, node_filter_id, reset_mode, reset_day, reset_interval_days,
		                    allowed_nodes, blocked_nodes, api_quota_mode, api_quota_period, api_quota_limit, api_enabled, created_at, updated_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			plan.Name, plan.Title, plan.ServiceStatus, plan.DurationDays,
			plan.DeviceLimit, plan.TrafficLimitBytes,
			plan.PriceCents, boolToInt(plan.Listed), plan.SortOrder, plan.RewriteProfileID,
			plan.NodeFilterID,
			plan.ResetMode, plan.ResetDay, plan.ResetIntervalDays,
			plan.AllowedNodes, plan.BlockedNodes,
			quotaModeOrDefault(plan.APIQuotaMode), quotaPeriodOrDefault(plan.APIQuotaPeriod), plan.APIQuotaLimit,
			boolToInt(plan.APIEnabled),
			plan.CreatedAt, plan.UpdatedAt)

		return err
	}

	_, err := s.db.Exec(
		`INSERT INTO plans (id, name, title, service_status, duration_days, device_limit, traffic_limit_bytes,
		                    price_cents, listed, sort_order, rewrite_profile_id, node_filter_id, reset_mode, reset_day, reset_interval_days,
		                    allowed_nodes, blocked_nodes, api_quota_mode, api_quota_period, api_quota_limit, api_enabled, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(id) DO UPDATE SET name = excluded.name,
		                               title = excluded.title,
		                               service_status = excluded.service_status,
		                               duration_days = excluded.duration_days,
		                               device_limit = excluded.device_limit,
		                               traffic_limit_bytes = excluded.traffic_limit_bytes,
		                               price_cents = excluded.price_cents,
		                               listed = excluded.listed,
		                               sort_order = excluded.sort_order,
		                               rewrite_profile_id = excluded.rewrite_profile_id,
		                               reset_mode = excluded.reset_mode,
		                               reset_day = excluded.reset_day,
		                               reset_interval_days = excluded.reset_interval_days,
		                               node_filter_id = excluded.node_filter_id,
		                               allowed_nodes = excluded.allowed_nodes,
		                               blocked_nodes = excluded.blocked_nodes,
		                               api_quota_mode = excluded.api_quota_mode,
		                               api_quota_period = excluded.api_quota_period,
		                               api_quota_limit = excluded.api_quota_limit,
		                               api_enabled = excluded.api_enabled,
		                               updated_at = excluded.updated_at`,
		plan.ID, plan.Name, plan.Title, plan.ServiceStatus, plan.DurationDays,
		plan.DeviceLimit, plan.TrafficLimitBytes,
		plan.PriceCents, boolToInt(plan.Listed), plan.SortOrder, plan.RewriteProfileID,
		plan.NodeFilterID,
		plan.ResetMode, plan.ResetDay, plan.ResetIntervalDays,
		plan.AllowedNodes, plan.BlockedNodes,
		quotaModeOrDefault(plan.APIQuotaMode), quotaPeriodOrDefault(plan.APIQuotaPeriod), plan.APIQuotaLimit,
		boolToInt(plan.APIEnabled),
		plan.CreatedAt, plan.UpdatedAt,
	)

	return err
}

// UpsertAccount 写入或更新账号。
func (s *Store) UpsertAccount(account Account) error {
	now := time.Now().Unix()
	if account.CreatedAt == 0 {
		account.CreatedAt = now
	}
	if account.UpdatedAt == 0 {
		account.UpdatedAt = account.CreatedAt
	}
	if account.Status == "" {
		account.Status = "pending"
	}

	// email 为空时必须写一个**唯一占位**，不能写空串：
	// accounts.email 是 `TEXT NOT NULL UNIQUE`，多个空串会互相冲突，
	// 而"没有邮箱"是合法状态（发卡网来的用户很多只留手机号或 QQ 号）。
	//
	// 线上事故：只有 qq 做了空值处理、email 漏了，于是第二个无邮箱用户
	// 建号时撞 `UNIQUE constraint failed: accounts.email`，
	// 整个支付回调发货失败 —— 用户付了钱、订单变成"已支付未发货"。
	//
	// 占位域名用 .invalid（RFC 2606 保留），永远不会误发信；
	// 后缀取 account_id 的哈希前 8 字节，保证唯一且不把账号名拼进邮箱。
	var email any
	if trimmed := strings.TrimSpace(account.Email); trimmed != "" {
		email = trimmed
	} else {
		sum := sha256.Sum256([]byte(account.AccountID))
		email = fmt.Sprintf("noemail-%x@noemail.invalid", sum[:8])
	}

	// qq 为空时必须写 NULL 而不是空串：
	// UNIQUE 约束下多个空串会互相冲突，而"没有 QQ"是合法状态。
	var qq any
	if strings.TrimSpace(account.QQ) != "" {
		qq = strings.TrimSpace(account.QQ)
	}

	_, err := s.db.Exec(
		`INSERT INTO accounts (account_id, email, qq, name, password_hash, status, registered_ip, review_note, reviewed_at, log_enabled, log_request_at, created_at, updated_at, last_login_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(account_id) DO UPDATE SET email = excluded.email,
		                                       qq = excluded.qq,
		                                       name = excluded.name,
		                                       password_hash = excluded.password_hash,
		                                       status = excluded.status,
		                                       registered_ip = excluded.registered_ip,
		                                       review_note = excluded.review_note,
		                                       reviewed_at = excluded.reviewed_at,
		                                       -- ⚠️ log_enabled **故意不覆盖**（等号右边是"已有的那一行"）。
		                                       --
		                                       -- 这一列是站长在后台按账号开的授权，只能由
		                                       -- SetAccountLogEnabled 改。如果这里跟着
		                                       -- excluded 覆盖，任何一次"整条账号 upsert"
		                                       --（注册、迁移、管理命令）都会把它悄悄关掉 ——
		                                       -- 站长看到的现象是"我明明开了日志，过几天又没了"，
		                                       -- 而且完全联想不到是 upsert 干的。
		                                       log_enabled = log_enabled,
		                                       -- log_request_at 同理：它是"站长点了请求上传"的
		                                       -- 时间戳，只能由 SetAccountLogRequest / 上传成功后清零，
		                                       -- 不能被一次整条 upsert 顺手抹掉（否则站长点了
		                                       -- 「请求上传」却被注册/迁移代码清掉，永远收不到日志）。
		                                       log_request_at = log_request_at,
		                                       updated_at = excluded.updated_at,
		                                       last_login_at = excluded.last_login_at`,
		account.AccountID, email, qq, account.Name, account.PasswordHash,
		account.Status, account.RegisteredIP, account.ReviewNote, account.ReviewedAt,
		account.LogEnabled, account.LogRequestAt, account.CreatedAt, account.UpdatedAt, account.LastLoginAt,
	)

	return err
}

// InsertAccountPlan 插入一条已分配套餐。
func (s *Store) InsertAccountPlan(plan AccountPlan) error {
	if plan.CreatedAt == 0 {
		plan.CreatedAt = time.Now().Unix()
	}
	if plan.ServiceStatus == "" {
		plan.ServiceStatus = "normal"
	}

	// 与 UpsertPlan 同一个理由：reset_mode 有 CHECK 约束，空串写不进去。
	if plan.ResetMode == "" {
		plan.ResetMode = ResetModeNone
	}

	// upstream_url_enc 是 NOT NULL：没有覆盖地址时要写空串而不是 NULL。
	// 让 "没有值" 只有一种表示（空串），避免下游到处判断 NULL 与 ""。
	upstreamURL := ""
	if plan.UpstreamURL != "" {
		encrypted, err := s.SealField(plan.UpstreamURL)
		if err != nil {
			return err
		}
		upstreamURL = encrypted
	}

	// plan_id 外键指向 plans（套餐**模板**）。订阅型套餐没有模板，
	// 这时必须写 NULL —— 写成订阅 id 会违反外键，而且语义上也是错的：
	// 订阅 id 和套餐模板 id 是两套独立的编号，没有任何关系。
	var planID any
	if plan.PlanID > 0 && plan.FromPlanTemplate {
		planID = plan.PlanID
	}

	_, err := s.db.Exec(
		`INSERT INTO account_plans
		   (account_id, grant_id, plan_id, title, plan_name, service_status, expires_at,
		    device_limit, traffic_limit_bytes, last_used_bytes, traffic_reset_at,
		    reset_mode, reset_day, reset_interval_days,
		    rewrite_profile_id, node_filter_id, upstream_id, upstream_url_enc, revoked_at, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		plan.AccountID, plan.GrantID, planID, plan.Title, plan.PlanName,
		plan.ServiceStatus, plan.ExpiresAt, plan.DeviceLimit, plan.TrafficLimitBytes,
		plan.LastUsedBytes, plan.TrafficResetAt,
		plan.ResetMode, plan.ResetDay, plan.ResetIntervalDays,
		plan.RewriteProfileID, plan.NodeFilterID, plan.UpstreamID, upstreamURL,
		plan.RevokedAt, plan.CreatedAt, plan.CreatedAt,
	)

	return err
}

// UpsertPublicLink 写入或更新公开订阅链接。
func (s *Store) UpsertPublicLink(link PublicLink) error {
	now := time.Now().Unix()
	if link.CreatedAt == 0 {
		link.CreatedAt = now
	}
	if link.UpdatedAt == 0 {
		link.UpdatedAt = link.CreatedAt
	}
	if link.ServiceStatus == "" {
		link.ServiceStatus = "normal"
	}

	encrypted, err := s.SealField(link.UpstreamURL)
	if err != nil {
		return err
	}

	// ⚠️ id == 0 必须走"不带 id 列"的插入。
	//
	// 与 UpsertPlan 同一个坑：SQLite 的 INTEGER PRIMARY KEY 只在值是 NULL 时
	// 自增，显式写 0 会**真的存成 rowid 0**。
	//
	// 这里的后果比 plan 那次更隐蔽：`ON CONFLICT(id) DO UPDATE` 意味着
	// **第二条 id=0 的链接会直接覆盖第一条**。站长给两个用户各发一条设密链接，
	// 后发的那条会把先发的顶掉 —— 第一个用户点开链接看到的是别人的账号名，
	// 而他的令牌已经不在库里了。线上实测撞到过（id=0 slug=setup-…）。
	if link.ID == 0 {
		_, err = s.db.Exec(
			`INSERT INTO public_links
			   (slug, title, enabled, service_status, device_limit, traffic_limit_bytes,
			    expires_at, access_password_hash, setup_token_hash, setup_token_expires,
			    owner_account_id, upstream_id, upstream_url_enc, rewrite_profile_id,
			    created_at, updated_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			link.Slug, link.Title, boolToInt(link.Enabled), link.ServiceStatus,
			link.DeviceLimit, link.TrafficLimitBytes, link.ExpiresAt,
			link.AccessPasswordHash, link.SetupTokenHash, link.SetupTokenExpires,
			nullableString(link.OwnerAccountID),
			link.UpstreamID, encrypted, link.RewriteProfileID,
			link.CreatedAt, link.UpdatedAt,
		)

		return err
	}

	_, err = s.db.Exec(
		`INSERT INTO public_links
		   (id, slug, title, enabled, service_status, device_limit, traffic_limit_bytes,
		    expires_at, access_password_hash, setup_token_hash, setup_token_expires,
		    owner_account_id, upstream_id, upstream_url_enc, rewrite_profile_id,
		    created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(id) DO UPDATE SET slug = excluded.slug,
		                               title = excluded.title,
		                               enabled = excluded.enabled,
		                               service_status = excluded.service_status,
		                               device_limit = excluded.device_limit,
		                               traffic_limit_bytes = excluded.traffic_limit_bytes,
		                               expires_at = excluded.expires_at,
		                               access_password_hash = excluded.access_password_hash,
		                               setup_token_hash = excluded.setup_token_hash,
		                               setup_token_expires = excluded.setup_token_expires,
		                               owner_account_id = excluded.owner_account_id,
		                               upstream_id = excluded.upstream_id,
		                               upstream_url_enc = excluded.upstream_url_enc,
		                               rewrite_profile_id = excluded.rewrite_profile_id,
		                               updated_at = excluded.updated_at`,
		link.ID, link.Slug, link.Title, boolToInt(link.Enabled), link.ServiceStatus,
		link.DeviceLimit, link.TrafficLimitBytes, link.ExpiresAt,
		link.AccessPasswordHash, link.SetupTokenHash, link.SetupTokenExpires,
		nullableString(link.OwnerAccountID),
		link.UpstreamID, encrypted, link.RewriteProfileID, link.CreatedAt, link.UpdatedAt,
	)

	return err
}

// quotaModeOrDefault / quotaPeriodOrDefault 把配额字段的零值补成合法值。
//
// plans.api_quota_mode 上有 CHECK (api_quota_mode IN ('total', 'period'))、
// api_quota_period 上有 CHECK (... IN ('day', 'week', 'month', 'quarter', 'year'))。
// 用户 API Key 那套能力删掉后，界面上不再有这两个字段，所有新建套餐传进来
// 的都是空串 —— 直接入库会撞 CHECK，所以在这里补默认值。
// 列本身保留：老库里的值不丢，将来要恢复这套能力也不用改表。
func quotaModeOrDefault(mode string) string {
	switch mode {
	case "period", "total":
		return mode
	default:
		return "total"
	}
}

// quotaPeriodOrDefault 见 quotaModeOrDefault。
func quotaPeriodOrDefault(period string) string {
	switch period {
	case "day", "week", "month", "quarter", "year":
		return period
	default:
		return "day"
	}
}

// nullableString 把空串写成 NULL。
//
// 需要它是因为 owner_account_id 有外键约束：空串**不是** NULL，
// 会被当成"引用了 account_id = ” 这个账号"而被外键拒绝。
func nullableString(value string) any {
	if value == "" {
		return nil
	}

	return value
}

// UpsertDevice 写入或更新设备。
func (s *Store) UpsertDevice(device Device) error {
	now := time.Now().Unix()
	if device.CreatedAt == 0 {
		device.CreatedAt = now
	}
	if device.LastSeenAt == 0 {
		device.LastSeenAt = device.CreatedAt
	}
	if device.Status == "" {
		device.Status = "pending"
	}
	if device.Platform == "" {
		device.Platform = "unknown"
	}

	// account_id 为空时必须写 NULL：外键指向 accounts，
	// 空串会变成一个指向不存在账号的引用而违反外键约束。
	var accountID any
	if device.AccountID != "" {
		accountID = device.AccountID
	}

	_, err := s.db.Exec(
		`INSERT INTO devices (device_id, account_id, key_id, public_key, name, platform, status, created_at, last_seen_at, last_seen_ip, activated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(device_id) DO UPDATE SET account_id = excluded.account_id,
		                                      key_id = excluded.key_id,
		                                      public_key = excluded.public_key,
		                                      name = excluded.name,
		                                      platform = excluded.platform,
		                                      status = excluded.status,
		                                      last_seen_at = excluded.last_seen_at,
		                                      last_seen_ip = excluded.last_seen_ip,
		                                      activated_at = excluded.activated_at`,
		device.DeviceID, accountID, device.KeyID, device.PublicKey, device.Name,
		device.Platform, device.Status, device.CreatedAt, device.LastSeenAt,
		device.LastSeenIP, device.ActivatedAt,
	)

	return err
}

// UpsertSession 写入或更新会话。
func (s *Store) UpsertSession(session Session) error {
	now := time.Now().Unix()
	if session.CreatedAt == 0 {
		session.CreatedAt = now
	}
	if session.LastUsedAt == 0 {
		session.LastUsedAt = session.CreatedAt
	}

	_, err := s.db.Exec(
		`INSERT INTO client_sessions (token_hash, account_id, device_id, created_at, expires_at, last_used_at)
		 VALUES (?, ?, ?, ?, ?, ?)
		 ON CONFLICT(token_hash) DO UPDATE SET account_id = excluded.account_id,
		                                       device_id = excluded.device_id,
		                                       expires_at = excluded.expires_at,
		                                       last_used_at = excluded.last_used_at`,
		session.TokenHash, session.AccountID, session.DeviceID,
		session.CreatedAt, session.ExpiresAt, session.LastUsedAt,
	)

	return err
}

// InsertNonce 记录一个已使用的 nonce。
func (s *Store) InsertNonce(nonce, accountID string, at int64) error {
	if at == 0 {
		at = time.Now().Unix()
	}

	_, err := s.db.Exec(
		`INSERT INTO used_nonces (nonce, account_id, used_at) VALUES (?, ?, ?)
		 ON CONFLICT(nonce) DO NOTHING`,
		nonce, accountID, at,
	)

	return err
}

// InsertRateEvent 记录一次限速事件。
func (s *Store) InsertRateEvent(bucket, key string, at int64) error {
	if at == 0 {
		at = time.Now().Unix()
	}

	_, err := s.db.Exec(
		`INSERT INTO rate_events (bucket, key, occurred_at) VALUES (?, ?, ?)`,
		bucket, key, at,
	)

	return err
}

// UpsertUpstreamUsage 写入上游用量基线。
func (s *Store) UpsertUpstreamUsage(usage UpstreamUsage) error {
	if usage.LastSeenAt == 0 {
		usage.LastSeenAt = time.Now().Unix()
	}

	_, err := s.db.Exec(
		`INSERT INTO upstream_usage (upstream_id, device_id, baseline_bytes, last_total_bytes, last_used_bytes, last_seen_at)
		 VALUES (?, ?, ?, ?, ?, ?)
		 ON CONFLICT(upstream_id, device_id) DO UPDATE SET baseline_bytes = excluded.baseline_bytes,
		                                                   last_total_bytes = excluded.last_total_bytes,
		                                                   last_used_bytes = excluded.last_used_bytes,
		                                                   last_seen_at = excluded.last_seen_at`,
		usage.UpstreamID, usage.DeviceID, usage.BaselineBytes,
		usage.LastTotalBytes, usage.LastUsedBytes, usage.LastSeenAt,
	)

	return err
}

// UpstreamUsageFor 读一条用量基线。没有记录时返回 ErrNotFound。
func (s *Store) UpstreamUsageFor(upstreamID int64, deviceID string) (*UpstreamUsage, error) {
	var usage UpstreamUsage

	err := s.db.QueryRow(
		`SELECT upstream_id, device_id, baseline_bytes, last_total_bytes, last_used_bytes, last_seen_at
		 FROM upstream_usage WHERE upstream_id = ? AND device_id = ?`,
		upstreamID, deviceID,
	).Scan(
		&usage.UpstreamID, &usage.DeviceID, &usage.BaselineBytes,
		&usage.LastTotalBytes, &usage.LastUsedBytes, &usage.LastSeenAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}

	return &usage, nil
}

// LinkUsage 是公开订阅链接的用量基线。
//
// 与 UpstreamUsage 分开的原因见 schema.sql 里 link_usage 的注释：
// 公开链接可以**没有关联上游**（用自己的快照地址），
// 而 upstream_usage 的 upstream_id 有外键约束，落不了那种行。
type LinkUsage struct {
	Slug           string
	BaselineBytes  int64
	LastTotalBytes int64
	LastUsedBytes  int64
	LastSeenAt     int64
}

// LinkUsageFor 读一条链接的用量基线。没有记录时返回 ErrNotFound。
func (s *Store) LinkUsageFor(slug string) (*LinkUsage, error) {
	var usage LinkUsage

	err := s.db.QueryRow(
		`SELECT slug, baseline_bytes, last_total_bytes, last_used_bytes, last_seen_at
		 FROM link_usage WHERE slug = ?`, slug,
	).Scan(
		&usage.Slug, &usage.BaselineBytes, &usage.LastTotalBytes,
		&usage.LastUsedBytes, &usage.LastSeenAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}

	return &usage, nil
}

// UpsertLinkUsage 写入一条链接的用量基线。
func (s *Store) UpsertLinkUsage(usage LinkUsage) error {
	if usage.LastSeenAt == 0 {
		usage.LastSeenAt = time.Now().Unix()
	}

	_, err := s.db.Exec(
		`INSERT INTO link_usage (slug, baseline_bytes, last_total_bytes, last_used_bytes, last_seen_at)
		 VALUES (?, ?, ?, ?, ?)
		 ON CONFLICT(slug) DO UPDATE SET baseline_bytes = excluded.baseline_bytes,
		                                 last_total_bytes = excluded.last_total_bytes,
		                                 last_used_bytes = excluded.last_used_bytes,
		                                 last_seen_at = excluded.last_seen_at`,
		usage.Slug, usage.BaselineBytes, usage.LastTotalBytes,
		usage.LastUsedBytes, usage.LastSeenAt,
	)

	return err
}

// InsertClientReport 写入一条客户端错误上报。
//
// 写完顺手裁掉超出保留条数的旧记录。上报是**排障用**的，不是审计归档 ——
// 现有 PHP 实现同样只留最近 500 条。不裁的话，一条 96 KB 的日志
// 乘以无限次上报，几个月就能把库撑到几个 GB。
func (s *Store) InsertClientReport(report ClientReport) error {
	if report.CreatedAt == 0 {
		report.CreatedAt = time.Now().Unix()
	}

	_, err := s.db.Exec(
		`INSERT INTO client_reports (account_id, device_id, platform, client_version, stage, message, ip, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		report.AccountID, report.DeviceID, report.Platform, report.ClientVersion,
		report.Stage, report.Message, report.IP, report.CreatedAt,
	)
	if err != nil {
		return err
	}

	if err := s.TrimClientReports(ClientReportRetention); err != nil {
		// 裁剪失败不影响这条上报已经落库的事实，不该让客户端看到错误。
		slog.Warn("failed to truncate a client report", "error", err)
	}

	return nil
}

// ClientReportRetention 是客户端上报的保留条数。
//
// 500 与现有 PHP 实现一致。按上报接口 96 KB 的上限粗算，
// 最坏情况约 48 MB —— 实际日志通常只有几 KB，真实占用远小于此。
const ClientReportRetention = 500

// TrimClientReports 只保留最近的 keep 条上报，其余删除。
func (s *Store) TrimClientReports(keep int) error {
	if keep <= 0 {
		return nil
	}

	_, err := s.db.Exec(
		`DELETE FROM client_reports WHERE id NOT IN (
		     SELECT id FROM client_reports ORDER BY created_at DESC, id DESC LIMIT ?
		 )`, keep)

	return err
}

/* ------------------------------------------------------------------ 辅助 */

func boolToInt(value bool) int {
	if value {
		return 1
	}

	return 0
}

func defaultJSON(value, fallback string) string {
	if strings.TrimSpace(value) == "" {
		return fallback
	}
	if !json.Valid([]byte(value)) {
		return fallback
	}

	return value
}

func isUniqueViolation(err error) bool {
	if err == nil {
		return false
	}

	return strings.Contains(err.Error(), "UNIQUE constraint failed")
}

package store

// ===========================================================================
// 上游订阅内容的落盘副本（`upstream_cache` 表）
// ===========================================================================
// 与 cncp 包里的**内存**缓存（upstreamcache.go）是一对：
//
//	内存缓存：挡"每次取配置都去上游跑一趟"的 1.2 秒
//	这张表  ：挡"进程重启 + 上游把服务器 IP 拉黑"之后的全员失败
//
// 线上真实场景（2026-10-25）：上游 zhehua.store 的 WAF 对面板服务器
// （124.220.0.170）返回 403，而进程重启后内存缓存是空的 —— 于是**所有**
// 该上游的用户取配置都拿到「订阅源暂不可用」，客户端只显示这一句，
// 站长与用户都看不出真正原因是"对方把我们的 IP 拦了"。
//
// 所以这里的判据很朴素：**只要历史上成功拉取过一次，就必须能把用户撑住**。
// 内容旧一点（节点列表可能几小时没刷新）远好过"整个面板的用户都连不上"。
//
// ===========================================================================
// 主键为什么是「地址 + UA 的指纹」而不是上游 id
// ===========================================================================
// 套餐可以**自带订阅地址**（account_plans.upstream_url_enc，站长给某个用户
// 单独配一条 IEPL 专线链接就是这种）。这条路径在 resolveConfigSource 里
// 造出来的是一个**没有 id 的临时上游**（ID = 0）：
//
//   · 用上游 id 当主键 → 所有"自带地址"的套餐都挤在 id=0 这一行上互相覆盖；
//   · 而且外键会直接失败（upstreams 表里没有 id=0 的行）。
//
// 用指纹当主键就没有这个问题：一条来源一行，互不干扰；换地址/换 UA 之后
// 指纹变了，旧副本自然**再也取不到**（正是我们要的"改了配置就别用旧内容"）。

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"
)

// UpstreamFingerprint 生成「地址 + UA」的指纹，用作缓存主键。
//
// 放在 store 包而不是 cncp 包：读写副本的几方（业务层、命令行工具）都要用
// **同一个**算法，复制一份迟早会漂移，而漂移的后果是"命令行灌进去的副本
// 业务层永远认不出来"——最难查的那类问题。
//
// 只取前 16 字节（32 个十六进制字符）：这里不是密码学用途，
// 只是"配置变了就别用旧缓存"的判据，碰撞概率可以忽略。
func UpstreamFingerprint(rawURL, userAgent string) string {
	sum := sha256.Sum256([]byte(rawURL + "\n" + userAgent))

	return hex.EncodeToString(sum[:16])
}

// UpstreamCacheEntry 是一条落盘副本。
type UpstreamCacheEntry struct {
	// Key 是 [UpstreamFingerprint]（地址 + UA）。
	Key string
	// UpstreamID 只用于排查与清理（0 = 套餐自带的地址，没有 upstreams 行）。
	UpstreamID int64
	// Label 是给人看的名字（上游名或套餐标题），日志/命令行里显示。
	Label     string
	UserAgent string
	Body      []byte
	Header    http.Header
	FetchedAt int64
}

// SaveUpstreamCache 写入（或覆盖）一条落盘副本。
//
// 写成功之后会顺手清掉**同一个上游**名下指纹不同的旧行：
// 站长换过地址之后，旧正文只会占空间，而且看起来像"还有兜底"。
func (s *Store) SaveUpstreamCache(entry UpstreamCacheEntry) error {
	if entry.Key == "" {
		return errors.New("store: 落盘副本缺少指纹")
	}
	if len(entry.Body) == 0 {
		return errors.New("store: 落盘副本正文为空")
	}

	headers := entry.Header
	if headers == nil {
		headers = http.Header{}
	}

	encoded, err := json.Marshal(headers)
	if err != nil {
		return fmt.Errorf("store: 序列化上游响应头失败：%w", err)
	}

	fetchedAt := entry.FetchedAt
	if fetchedAt <= 0 {
		fetchedAt = time.Now().Unix()
	}

	_, err = s.db.Exec(
		`INSERT INTO upstream_cache (cache_key, upstream_id, label, user_agent, body, headers, fetched_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(cache_key) DO UPDATE SET
		     upstream_id = excluded.upstream_id,
		     label       = excluded.label,
		     user_agent  = excluded.user_agent,
		     body        = excluded.body,
		     headers     = excluded.headers,
		     fetched_at  = excluded.fetched_at`,
		entry.Key, entry.UpstreamID, entry.Label, entry.UserAgent, entry.Body, string(encoded), fetchedAt,
	)
	if err != nil {
		return fmt.Errorf("store: 写入上游落盘副本失败：%w", err)
	}

	// 只清理"真实上游"的旧指纹行；UpstreamID = 0 的是套餐自带地址，
	// 不同套餐之间互不相干，不能按 id 清。
	if entry.UpstreamID > 0 {
		if _, err := s.db.Exec(
			`DELETE FROM upstream_cache WHERE upstream_id = ? AND cache_key <> ?`,
			entry.UpstreamID, entry.Key,
		); err != nil {
			return fmt.Errorf("store: 清理上游旧副本失败：%w", err)
		}
	}

	return nil
}

// LoadUpstreamCache 按指纹读一条落盘副本。没有时返回 (nil, nil) ——
// "没有副本"是正常状态，不该让调用方区别对待 sql.ErrNoRows。
func (s *Store) LoadUpstreamCache(key string) (*UpstreamCacheEntry, error) {
	if key == "" {
		return nil, nil
	}

	row := s.db.QueryRow(
		`SELECT cache_key, upstream_id, label, user_agent, body, headers, fetched_at
		 FROM upstream_cache WHERE cache_key = ?`,
		key,
	)

	entry, err := scanUpstreamCache(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}

	return entry, nil
}

// AllUpstreamCache 读出所有副本（启动预热用）。
//
// 预热时只需要"有没有、新不新、正文是什么"，一次读全最省事：
// 订阅正文本身也就几十 KB ~ 几 MB，启动时读一次是毫秒级。
func (s *Store) AllUpstreamCache() ([]UpstreamCacheEntry, error) {
	rows, err := s.db.Query(
		`SELECT cache_key, upstream_id, label, user_agent, body, headers, fetched_at
		 FROM upstream_cache`)
	if err != nil {
		return nil, fmt.Errorf("store: failed to read the upstream disk copy：%w", err)
	}
	defer rows.Close()

	entries := make([]UpstreamCacheEntry, 0, 4)

	for rows.Next() {
		entry, err := scanUpstreamCache(rows)
		if err != nil {
			return nil, err
		}

		entries = append(entries, *entry)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: 遍历上游落盘副本失败：%w", err)
	}

	return entries, nil
}

// DeleteUpstreamCache 按指纹删除一条副本。
func (s *Store) DeleteUpstreamCache(key string) error {
	if key == "" {
		return nil
	}

	if _, err := s.db.Exec(`DELETE FROM upstream_cache WHERE cache_key = ?`, key); err != nil {
		return fmt.Errorf("store: 删除上游落盘副本失败：%w", err)
	}

	return nil
}

// DeleteUpstreamCacheByUpstream 删掉某个上游名下的所有副本（命令行清理用）。
func (s *Store) DeleteUpstreamCacheByUpstream(upstreamID int64) error {
	if _, err := s.db.Exec(`DELETE FROM upstream_cache WHERE upstream_id = ?`, upstreamID); err != nil {
		return fmt.Errorf("store: 删除上游落盘副本失败：%w", err)
	}

	return nil
}

// rowScanner 让下面那个扫描函数同时适用于 *sql.Row 与 *sql.Rows。
type rowScanner interface {
	Scan(dest ...any) error
}

func scanUpstreamCache(row rowScanner) (*UpstreamCacheEntry, error) {
	var (
		entry   UpstreamCacheEntry
		body    []byte
		headers string
	)

	if err := row.Scan(&entry.Key, &entry.UpstreamID, &entry.Label, &entry.UserAgent, &body, &headers, &entry.FetchedAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}

		return nil, fmt.Errorf("store: 解析上游落盘副本失败：%w", err)
	}

	entry.Body = body

	// 响应头解析失败**不是**致命错误：正文才是配置，头部只是流量信息。
	// 这里退化成空头，让下游走"拿不到流量信息就按待统计处理"的分支。
	decoded := http.Header{}
	if headers != "" {
		_ = json.Unmarshal([]byte(headers), &decoded)
	}
	entry.Header = decoded

	return &entry, nil
}

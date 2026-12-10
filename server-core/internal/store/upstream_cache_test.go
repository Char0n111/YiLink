package store_test

import (
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/cupzz/cncp-server/internal/store"
)

// ===========================================================================
// 上游落盘副本（upstream_cache 表）
// ===========================================================================
// 为什么这几条用例重要：这张表是 2026-10-25 那次线上事故（上游 WAF 对面板
// 服务器 IP 返回 403 + 进程重启后内存缓存为空 → 用户「订阅源暂不可用」）
// 的最后一道兜底。它要是写不进去、读不出来，或者该失效时不失效，兜底就是假的。

// TestUpstreamCacheRoundTrip 钉住"写进去能原样读出来"。
func TestUpstreamCacheRoundTrip(t *testing.T) {
	data := openTestStore(t)

	header := http.Header{}
	header.Set("subscription-userinfo", "upload=1; download=2; total=100")
	header.Set("Content-Type", "text/yaml")

	body := []byte("proxies:\n  - {name: \"香港 01\", type: ss}\n")

	err := data.SaveUpstreamCache(store.UpstreamCacheEntry{
		Key:        "key-a",
		UpstreamID: 1,
		Label:      "折花专线",
		UserAgent:  "clash-verge/v1.0.0",
		Body:       body,
		Header:     header,
		FetchedAt:  1790000000,
	})
	if err != nil {
		t.Fatalf("写入落盘副本失败：%v", err)
	}

	entry, err := data.LoadUpstreamCache("key-a")
	if err != nil {
		t.Fatalf("读取落盘副本失败：%v", err)
	}
	if entry == nil {
		t.Fatal("刚写进去的副本读不到")
	}

	if string(entry.Body) != string(body) {
		t.Errorf("正文不一致：%q != %q", entry.Body, body)
	}
	if entry.UpstreamID != 1 {
		t.Errorf("上游 id 应原样保存，得到 %d", entry.UpstreamID)
	}
	if entry.Label != "折花专线" {
		t.Errorf("标签应原样保存，得到 %q", entry.Label)
	}
	if entry.UserAgent != "clash-verge/v1.0.0" {
		t.Errorf("UA 应原样保存，得到 %q", entry.UserAgent)
	}
	if entry.FetchedAt != 1790000000 {
		t.Errorf("写入时间应原样保存，得到 %d", entry.FetchedAt)
	}
	// 响应头必须能往返：subscription-userinfo 决定"剩余流量"怎么显示。
	if got := entry.Header.Get("subscription-userinfo"); got != "upload=1; download=2; total=100" {
		t.Errorf("响应头没保住：%q", got)
	}
}

// TestUpstreamCacheMissingIsNil 钉住"没有副本"是正常状态，不是错误。
func TestUpstreamCacheMissingIsNil(t *testing.T) {
	data := openTestStore(t)

	entry, err := data.LoadUpstreamCache("nope")
	if err != nil {
		t.Fatalf("没有副本时不该报错：%v", err)
	}
	if entry != nil {
		t.Fatalf("没有副本时应返回 nil，得到 %+v", entry)
	}
}

// TestUpstreamCacheSameKeyOverwrites 钉住"同一个来源只有一行"。
//
// 一次成功拉取之后每个 TTL 周期都会刷新一次，若每次都插一行，
// 库会被同一份几 MB 的正文撑爆。
func TestUpstreamCacheSameKeyOverwrites(t *testing.T) {
	data := openTestStore(t)

	for _, body := range []string{"first", "second", "third"} {
		err := data.SaveUpstreamCache(store.UpstreamCacheEntry{
			Key:        "key-same",
			UpstreamID: 1,
			Body:       []byte(body),
		})
		if err != nil {
			t.Fatalf("写入失败：%v", err)
		}
	}

	entry, err := data.LoadUpstreamCache("key-same")
	if err != nil {
		t.Fatalf("读取失败：%v", err)
	}
	if entry == nil || string(entry.Body) != "third" {
		t.Fatalf("同一来源应只保留最新一份，得到 %+v", entry)
	}

	all, err := data.AllUpstreamCache()
	if err != nil {
		t.Fatalf("读取全部副本失败：%v", err)
	}
	if len(all) != 1 {
		t.Fatalf("同一来源应只有 1 行，得到 %d 行", len(all))
	}
}

// TestUpstreamCachePrunesOldKeyOfSameUpstream 钉住"换了地址之后旧副本被清掉"。
func TestUpstreamCachePrunesOldKeyOfSameUpstream(t *testing.T) {
	data := openTestStore(t)

	if err := data.SaveUpstreamCache(store.UpstreamCacheEntry{
		Key: "old-url", UpstreamID: 1, Body: []byte("old"),
	}); err != nil {
		t.Fatalf("写入旧副本失败：%v", err)
	}

	if err := data.SaveUpstreamCache(store.UpstreamCacheEntry{
		Key: "new-url", UpstreamID: 1, Body: []byte("new"),
	}); err != nil {
		t.Fatalf("写入新副本失败：%v", err)
	}

	if entry, err := data.LoadUpstreamCache("old-url"); err != nil || entry != nil {
		t.Fatalf("旧指纹的行应被清掉，得到 %+v / %v", entry, err)
	}
	if entry, err := data.LoadUpstreamCache("new-url"); err != nil || entry == nil {
		t.Fatalf("新副本应还在，得到 %+v / %v", entry, err)
	}
}

// TestUpstreamCacheKeepsPlanURLsSeparately 钉住"自带地址的套餐互不覆盖"。
//
// 站长给不同用户配不同的专线链接时，这些上游在库里都**没有 id**（都是 0）。
// 若按 id 归档，第二个用户写入就会顶掉第一个用户的副本 —— 出了事谁都救不回来。
func TestUpstreamCacheKeepsPlanURLsSeparately(t *testing.T) {
	data := openTestStore(t)

	if err := data.SaveUpstreamCache(store.UpstreamCacheEntry{
		Key: "plan-a", UpstreamID: 0, Body: []byte("a"),
	}); err != nil {
		t.Fatalf("写入失败：%v", err)
	}
	if err := data.SaveUpstreamCache(store.UpstreamCacheEntry{
		Key: "plan-b", UpstreamID: 0, Body: []byte("b"),
	}); err != nil {
		t.Fatalf("写入失败：%v", err)
	}

	if entry, err := data.LoadUpstreamCache("plan-a"); err != nil || entry == nil {
		t.Fatalf("第一个套餐的副本不该被顶掉，得到 %+v / %v", entry, err)
	}
	if entry, err := data.LoadUpstreamCache("plan-b"); err != nil || entry == nil {
		t.Fatalf("第二个套餐的副本应存在，得到 %+v / %v", entry, err)
	}
}

// TestUpstreamCacheDelete 钉住"能清掉"（站长换地址后用得上）。
func TestUpstreamCacheDelete(t *testing.T) {
	data := openTestStore(t)

	if err := data.SaveUpstreamCache(store.UpstreamCacheEntry{
		Key: "key-del", Body: []byte("body"),
	}); err != nil {
		t.Fatalf("写入失败：%v", err)
	}

	if err := data.DeleteUpstreamCache("key-del"); err != nil {
		t.Fatalf("删除失败：%v", err)
	}

	entry, err := data.LoadUpstreamCache("key-del")
	if err != nil {
		t.Fatalf("删除后读取不该报错：%v", err)
	}
	if entry != nil {
		t.Fatalf("删除后应读不到，得到 %+v", entry)
	}
}

// TestUpstreamFingerprintTracksURLAndUserAgent 钉住指纹的语义：
// **地址或 UA 任一变化都必须变**。
//
// 反过来的后果很严重：站长把上游换成了另一个机场，而指纹没变 →
// 用户拿到上一个机场的节点，谁也不知道为什么全都不通。
func TestUpstreamFingerprintTracksURLAndUserAgent(t *testing.T) {
	base := store.UpstreamFingerprint("https://a.example.com/sub", "clash-verge/v1.0.0")

	if got := store.UpstreamFingerprint("https://a.example.com/sub", "clash-verge/v1.0.0"); got != base {
		t.Errorf("同样的地址与 UA 必须得到同样的指纹：%q != %q", got, base)
	}

	if got := store.UpstreamFingerprint("https://b.example.com/sub", "clash-verge/v1.0.0"); got == base {
		t.Error("换了地址，指纹必须变")
	}

	if got := store.UpstreamFingerprint("https://a.example.com/sub", "FlClash/v0.8.92"); got == base {
		t.Error("换了 UA，指纹必须变")
	}
}

// TestUpstreamCacheDefaultFetchedAt 钉住"没给写入时间就用当前时间"。
//
// 这个字段决定预热日志里"落盘于…"以及"副本有多旧"，写成 0 会显示 1970 年。
func TestUpstreamCacheDefaultFetchedAt(t *testing.T) {
	data := openTestStore(t)

	before := time.Now().Unix()

	if err := data.SaveUpstreamCache(store.UpstreamCacheEntry{
		Key: "key-time", Body: []byte("b"),
	}); err != nil {
		t.Fatalf("写入失败：%v", err)
	}

	entry, err := data.LoadUpstreamCache("key-time")
	if err != nil || entry == nil {
		t.Fatalf("读取失败：%v / %+v", err, entry)
	}

	if entry.FetchedAt < before || entry.FetchedAt > time.Now().Unix()+1 {
		t.Errorf("写入时间应落在当前附近，得到 %d（现在 %d）", entry.FetchedAt, before)
	}
}

/* ------------------------------------------------------------------ 工具 */

func openTestStore(t *testing.T) *store.Store {
	t.Helper()

	data, err := store.Open(filepath.Join(t.TempDir(), "cncp.db"))
	if err != nil {
		t.Fatalf("打开数据库失败：%v", err)
	}

	t.Cleanup(func() { _ = data.Close() })

	return data
}

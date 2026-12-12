package cncp

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/cupzz/cncp-server/internal/store"
	"github.com/cupzz/cncp-server/internal/upstream"
)

// ===========================================================================
// 上游订阅缓存
// ===========================================================================
//
// 为什么需要它
//
//	每一次「取配置」都会真的去请求一次上游订阅。实测（服务器本机到上游）：
//
//	    DNS 241ms + TCP 连接 188ms + TLS 握手 452ms + 首字节 → 总计 1216ms
//
//	也就是说光是在服务端这一步，用户每次点「连接」就要等 1.2 秒 ——
//	而这 1.2 秒跟加密、跟客户端都无关，纯粹是一次跨公网 HTTPS 往返。
//
//	订阅内容（节点列表）其实很少变。把它缓存起来，绝大多数连接
//	就不需要再等这一次往返了。
//
// ===========================================================================
// 为什么不是「简单的 TTL 缓存」
// ===========================================================================
// 只用 TTL 的话，只有"上一个人在 TTL 内取过"时下一个人才能快。
// 用户少的时候（几分钟才有人连一次）缓存**永远命中不了**，
// 等于没做 —— 而用户感受到的仍然是每次连接都卡一下。
//
// 所以这里用的是「**先给旧副本，再后台刷新**」：
//
//	有缓存且新鲜      → 直接用，不发请求
//	有缓存但已过期    → **立刻把旧副本给用户**，同时后台去刷新
//	没有缓存          → 只能同步取一次（服务启动后的第一次，或换了上游地址）
//
// 代价是节点列表最多可能旧一个 TTL 周期。对"节点列表"这种东西，
// 旧 60 秒远比让每个用户干等 1.2 秒划算；而且换节点本来就要重连才生效。
//
// 另外两条都是「不要因为上游抖动就让用户连不上」：
//   - 后台刷新失败时**保留旧副本**，不把缓存清掉；
//   - 没有缓存时同步取失败，回的是错误（这时确实没东西可给）。
type upstreamKey struct {
	upstreamID int64
	// url 与 userAgent 都进 key：站长改了地址或改了 UA 之后必须立刻失效，
	// 否则会拿旧地址的内容继续发下去。
	url       string
	userAgent string
}

type upstreamEntry struct {
	// fetchMu 串行化「没有缓存时的同步取」。
	//
	// 没有它的话，服务刚起来、缓存还空着的时候有 10 台设备同时连接，
	// 就会同时向上游发 10 个请求 —— 上游多半会限速甚至封掉。
	fetchMu sync.Mutex

	// mu 保护下面三个字段。
	mu         sync.Mutex
	result     *upstream.Result
	fetchedAt  time.Time
	refreshing bool
}

type upstreamCache struct {
	mu      sync.Mutex
	entries map[upstreamKey]*upstreamEntry
}

func newUpstreamCache() *upstreamCache {
	return &upstreamCache{entries: make(map[upstreamKey]*upstreamEntry)}
}

func (c *upstreamCache) entryFor(key upstreamKey) *upstreamEntry {
	c.mu.Lock()
	defer c.mu.Unlock()

	entry, ok := c.entries[key]
	if !ok {
		entry = &upstreamEntry{}
		c.entries[key] = entry
	}

	return entry
}

// snapshot 读一次缓存状态。
func (e *upstreamEntry) snapshot() (result *upstream.Result, fetchedAt time.Time, refreshing bool) {
	e.mu.Lock()
	defer e.mu.Unlock()

	return e.result, e.fetchedAt, e.refreshing
}

// store 写入新取到的内容。
func (e *upstreamEntry) store(result *upstream.Result) {
	e.mu.Lock()
	defer e.mu.Unlock()

	e.result = result
	e.fetchedAt = time.Now()
}

// startRefresh 起一个后台刷新。已经在刷新时直接返回（不重复发请求）。
func (e *upstreamEntry) startRefresh(fetch func() (*upstream.Result, error), describe string) {
	e.mu.Lock()
	if e.refreshing {
		e.mu.Unlock()

		return
	}
	e.refreshing = true
	e.mu.Unlock()

	go func() {
		defer func() {
			e.mu.Lock()
			e.refreshing = false
			e.mu.Unlock()
		}()

		// 这次刷新是在响应**写回之后**才继续跑的，所以 fetch 闭包里
		// 必须用独立的 context（见 fetchUpstream 传进来的那个）——
		// 用请求的 ctx 会立刻被取消，刷新等于没做。
		started := time.Now()
		result, err := fetch()

		if err != nil {
			// 保留旧副本 —— 上游抖一下不该让缓存变空
			slog.Warn("background upstream refresh failed; keeping the old copy",
				"upstream", describe,
				"error", err,
				"耗时", time.Since(started).Round(time.Millisecond),
			)

			return
		}

		e.store(result)
		slog.Info("background upstream refresh succeeded",
			"upstream", describe,
			"耗时", time.Since(started).Round(time.Millisecond),
		)
	}()
}

// upstreamRefreshTimeout 是后台刷新的上限。
//
// 给得比较宽松：它是后台任务，慢一点不影响任何用户；
// 但必须有上限，否则上游挂起会留下一个永远不退出的 goroutine。
const upstreamRefreshTimeout = 30 * time.Second

// fetchUpstream 取上游内容。这是**唯一**该被调用的入口。
//
// ttl <= 0 表示关闭缓存，行为与加缓存之前完全一致（每次真取）。
func (s *Service) fetchUpstream(
	ctx context.Context,
	source ConfigSource,
	userAgent string,
	ttl time.Duration,
) (*upstream.Result, error) {
	key := upstreamKey{
		upstreamID: source.Upstream.ID,
		url:        source.Upstream.URL,
		userAgent:  userAgent,
	}

	// 关闭缓存时直接走原路径，不碰缓存表
	if ttl <= 0 {
		return s.upstream.Fetch(ctx, source.Upstream.URL, userAgent)
	}

	name := source.Upstream.Name
	hash := store.UpstreamFingerprint(source.Upstream.URL, userAgent)
	entry := s.upstreamCache.entryFor(key)

	fetch := func() (*upstream.Result, error) {
		started := time.Now()
		result, err := s.upstream.Fetch(ctx, source.Upstream.URL, userAgent)
		if err == nil {
			slog.Info("fetching upstream subscription",
				"upstream", name,
				"耗时", time.Since(started).Round(time.Millisecond),
				"大小", len(result.Body),
			)

			// 成功一次就落盘（见 store/upstream_cache.go）：进程重启或上游
			// 突然拉黑我们时，这份副本是**唯一**还能把用户撑住的东西。
			s.persistUpstream(source, userAgent, hash, result)
		}

		return result, err
	}

	cached, fetchedAt, _ := entry.snapshot()

	if cached != nil {
		if time.Since(fetchedAt) < ttl {
			return cached, nil
		}

		// 已过期：**先把旧副本给用户**，刷新放到后台。
		//
		// 注意这里用的是独立的 context，不是请求的 ctx —— 见 startRefresh。
		entry.startRefresh(func() (*upstream.Result, error) {
			refreshCtx, cancel := context.WithTimeout(context.Background(), upstreamRefreshTimeout)
			defer cancel()

			started := time.Now()
			result, err := s.upstream.Fetch(refreshCtx, source.Upstream.URL, userAgent)
			if err == nil {
				slog.Info("fetching upstream subscription（后台）",
					"upstream", name,
					"耗时", time.Since(started).Round(time.Millisecond),
					"大小", len(result.Body),
				)

				s.persistUpstream(source, userAgent, hash, result)
			}

			return result, err
		}, name)

		return cached, nil
	}

	// 没有缓存：只能同步取。并发时排队，只发一次请求。
	entry.fetchMu.Lock()
	defer entry.fetchMu.Unlock()

	// 等锁期间别人可能已经取好了，再查一次
	if cached, fetchedAt, _ := entry.snapshot(); cached != nil && time.Since(fetchedAt) < ttl {
		return cached, nil
	}

	result, err := fetch()
	if err != nil {
		// 同步取失败时若已有旧副本（例如 ttl 关着又刚好过期），宁可给旧的
		if stale, _, _ := entry.snapshot(); stale != nil {
			slog.Warn("synchronous upstream fetch failed; using the old copy",
				"upstream", name, "error", err)

			return stale, nil
		}

		// 内存里也没有 —— 最后一道兜底：**落盘副本**（store/upstream_cache.go）。
		//
		// 这是 2026-10-25 那次「上游 WAF 把面板服务器 IP 拉黑 403」事故的补丁：
		// 当时进程重启后内存缓存是空的，所有用户一起拿到「订阅源暂不可用」，
		// 而磁盘上其实连一份可用的副本都没有 —— 因为从来没落过盘。
		if stored := s.loadStoredUpstream(source, userAgent, hash); stored != nil {
			slog.Warn("upstream fetch failed; falling back to disk copy (may be stale)",
				"upstream", name, "error", err)

			entry.store(stored)

			return stored, nil
		}

		return nil, err
	}

	entry.store(result)

	return result, nil
}

// warmUpstreamCache 在服务启动后**后台**预热一次缓存。
//
// 目的：部署之后第一个连接的用户不用等那 1.2 秒。
// 放后台而不是启动路径上：上游不通时不该拖慢服务启动。
//
// ⚠️ 顺序很重要：**先从落盘副本恢复，再去网络取**。
// 反过来（先取再恢复）在"上游把服务器 IP 拉黑"的场景下等于没恢复 ——
// 那正是 2026-10-25 那次事故：进程重启、上游 403、内存缓存空，
// 于是所有用户当场失效，而磁盘上一份副本都没有。
func (s *Service) warmUpstreamCache() {
	ttl := s.upstreamCacheTTL()
	if ttl <= 0 {
		return
	}

	go func() {
		sources, err := s.store.AllUpstreams()
		if err != nil {
			slog.Warn("upstream cache warm-up: upstream read failed", "error", err)

			return
		}

		// ---- 1) 落盘副本先灌进内存（不发任何网络请求）----
		stored, err := s.store.AllUpstreamCache()
		if err != nil {
			slog.Warn("upstream cache warm-up: disk copy read failed", "error", err)
		}

		storedByID := make(map[string]store.UpstreamCacheEntry, len(stored))
		for _, entry := range stored {
			storedByID[entry.Key] = entry
		}

		for _, item := range sources {
			if item.URLDecryptError != nil {
				continue
			}

			// 按"地址 + UA"的指纹找副本：站长换过地址/UA 之后指纹变了，
			// 旧副本自然取不到 —— 绝不会把另一个机场的节点发出去。
			entry, ok := storedByID[store.UpstreamFingerprint(item.URL, item.UserAgent)]
			if !ok {
				continue
			}

			key := upstreamKey{upstreamID: item.ID, url: item.URL, userAgent: item.UserAgent}
			s.upstreamCache.entryFor(key).store(&upstream.Result{
				Body:   entry.Body,
				Header: entry.Header,
			})

			slog.Info("upstream cache restored from disk copy",
				"upstream", item.Name,
				"大小", len(entry.Body),
				"落盘于", time.Unix(entry.FetchedAt, 0).Format(time.DateTime),
			)
		}

		// ---- 2) 再去网络刷新 ----
		for _, item := range sources {
			if !item.Enabled || item.URLDecryptError != nil {
				continue
			}

			source := ConfigSource{Upstream: &item}

			ctx, cancel := context.WithTimeout(context.Background(), upstreamRefreshTimeout)
			_, err := s.fetchUpstream(ctx, source, item.UserAgent, ttl)
			cancel()

			if err != nil {
				slog.Warn("upstream cache warm-up failed (startup unaffected)",
					"upstream", item.Name, "error", err)

				continue
			}

			slog.Info("upstream cache warmed", "upstream", item.Name)
		}
	}()
}

// persistUpstream 把一次成功拉取的内容落盘（best effort，失败只记日志）。
//
// 为什么要异步：落盘是 sqlite 写，虽然快，但不该让"用户取配置"这条路径
// 等它。丢一次写入的代价只是"下次重启少一份兜底"，比让请求变慢划算。
func (s *Service) persistUpstream(source ConfigSource, userAgent, hash string, result *upstream.Result) {
	if s.store == nil || source.Upstream == nil || result == nil || len(result.Body) == 0 {
		return
	}

	entry := store.UpstreamCacheEntry{
		Key:        hash,
		UpstreamID: source.Upstream.ID,
		Label:      source.Upstream.Name,
		UserAgent:  userAgent,
		Body:       result.Body,
		Header:     result.Header,
	}

	go func() {
		if err := s.store.SaveUpstreamCache(entry); err != nil {
			slog.Warn("failed to write upstream disk copy (delivery unaffected)",
				"upstream", source.Upstream.Name, "error", err)
		}
	}()
}

// loadStoredUpstream 读落盘副本，指纹不匹配时返回 nil。
func (s *Service) loadStoredUpstream(source ConfigSource, userAgent, hash string) *upstream.Result {
	if s.store == nil || source.Upstream == nil {
		return nil
	}

	entry, err := s.store.LoadUpstreamCache(hash)
	if err != nil {
		slog.Warn("failed to read the upstream disk copy",
			"upstream", source.Upstream.Name, "error", err)

		return nil
	}

	if entry == nil {
		return nil
	}

	return &upstream.Result{
		Body:   entry.Body,
		Header: entry.Header,
	}
}

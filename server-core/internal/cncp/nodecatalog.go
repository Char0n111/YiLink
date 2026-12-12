package cncp

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/cupzz/cncp-server/internal/clashcfg"
	"github.com/cupzz/cncp-server/internal/singbox"
	"github.com/cupzz/cncp-server/internal/store"
)

// 本文件给「节点筛选模板」的勾选界面提供数据。
//
// ===========================================================================
// 为什么要单独一条取数路径
// ===========================================================================
// 节点筛选模板是**跨套餐**的：一个模板被多个套餐引用，而每个套餐可能套着
// 不同的改写档案（改名、删节点）。筛选规则最终作用在**改写之后**的名字上，
// 所以严格来说"这条规则能勾哪些节点"取决于配套餐的改写档案。
//
// 但站长配模板的时候还没决定给哪个套餐用，界面只能给一个合理的候选集。
// 这里给的是**上游原始节点名**（不套任何改写档案）——它覆盖绝大多数情况，
// 因为大多数套餐不套档案；套了档案的套餐，界面上会提示"以改写后的名字为准"。
//
// 之前这里是让站长手打节点名（一行一个），结果：
//   · 打错一个字规则就静默失效，配置看起来正常、节点一个没少；
//   · 上游换了节点名，模板里的名字全对不上，站长完全看不出来。
// 改成勾选就是从真实上游取名字，对不上就是没有，一眼可见。

const (
	// nodeCatalogTimeout 是单条上游的取数上限。
	//
	// 为什么必须有：这个页面要**同步**把每条上游的节点都拉一遍才能渲染勾选框。
	// 上游是站长自己填的第三方地址，挂掉、返回 403、或者只接受特定 UA 的情况都
	// 遇到过（有个上游一直回 403）。串行 + 无限等的结果就是整页 504，站长看到
	// 的是"打不开"，而真正的原因只是某一条上游不响应。
	// 超时后这条上游标红提示，其它上游照常可以勾。
	nodeCatalogTimeout = 8 * time.Second

	// nodeCatalogConcurrency 是同时在拉的上游条数。
	// 上游都是第三方，一次全并发容易被限速，也占满本机连接数。
	nodeCatalogConcurrency = 3
)

// NodeFilterUpstreamNodes 是「一条上游 + 它在原始状态下的节点名」。
type NodeFilterUpstreamNodes struct {
	// ID 是上游主键。0 保留给"所有上游（并集）"，不是真实上游。
	ID int64
	// Name 是上游名（上游页里填的那个）。
	Name string
	// Nodes 是这条上游的原始节点名，保持配置里的顺序。
	Nodes []string
	// Error 非空表示这条上游没取到；别的上游不受影响，仍可勾选。
	Error string
}

// NodeFilterNodeGroups 返回每条**已启用**上游的原始节点名，供勾选界面使用。
//
// 停用的上游不返回：筛选规则对停用的上游本来也不会生效，列出来只会让站长
// 勾了一堆用不上的名字。任何一条上游取失败只写进它自己的 Error，不影响其它。
//
// 并发拉取的原因见 nodeCatalogTimeout 的注释：串行会让整页耗时等于所有上游
// 耗时之和，一条挂掉的地址就能把页面拖到网关超时。
func (s *Service) NodeFilterNodeGroups(ctx context.Context) []NodeFilterUpstreamNodes {
	upstreams, err := s.store.AllUpstreams()
	if err != nil {
		return []NodeFilterUpstreamNodes{{Error: "读取上游列表失败：" + err.Error()}}
	}

	picked := make([]store.Upstream, 0, len(upstreams))

	for _, upstream := range upstreams {
		if upstream.Enabled {
			picked = append(picked, upstream)
		}
	}

	groups := make([]NodeFilterUpstreamNodes, len(picked))

	var wait sync.WaitGroup

	slots := make(chan struct{}, nodeCatalogConcurrency)

	for index := range picked {
		upstream := picked[index]

		groups[index] = NodeFilterUpstreamNodes{ID: upstream.ID, Name: upstream.Name}

		switch {
		case upstream.URLDecryptError != nil:
			groups[index].Error = "上游地址无法解密（master.key 与数据是否一起恢复过？）"

		case upstream.URL == "":
			groups[index].Error = "这条上游没有填地址"

		default:
			wait.Add(1)

			// 每个 goroutine 只写自己那一格，互不干扰，所以不需要加锁。
			go func(position int, target store.Upstream) {
				defer wait.Done()

				slots <- struct{}{}

				defer func() { <-slots }()

				itemCtx, cancel := context.WithTimeout(ctx, nodeCatalogTimeout)
				defer cancel()

				// profile 传 nil：rewriteOptions(nil) 返回空选项，
				// ApplyRewrite 对空选项是字节级原样透传 —— 拿到的就是原始节点名。
				names, nameErr := s.rawUpstreamNodeNames(itemCtx, &target)
				if nameErr != nil {
					groups[position].Error = nodeLookupErrorText(nameErr)
					return
				}

				groups[position].Nodes = realNodeNames(names)
			}(index, upstream)
		}
	}

	wait.Wait()

	return groups
}

// rawUpstreamNodeNames 取一条上游的原始节点名（不套任何改写档案）。
//
// 与 planNodeNamesFor 的区别只有一处，但这一处决定了后台页面能不能打开：
// 这里**走订阅缓存**（ttl = upstreamCacheTTL()），而 planNodeNamesFor 传的是 0，
// 也就是每次真拉网络。用户订阅那条路径需要尽量新鲜，所以不走缓存；
// 但后台"配置筛选模板"只是个编辑界面，上游挂了也得能打开 —— 有旧副本就先用旧副本，
// 过期刷新交给后台 goroutine，页面立刻返回。
func (s *Service) rawUpstreamNodeNames(
	ctx context.Context, upstream *store.Upstream,
) ([]string, error) {
	result, err := s.fetchUpstream(
		ctx, ConfigSource{Upstream: upstream}, upstream.UserAgent, s.upstreamCacheTTL())
	if err != nil {
		return nil, errors.New("upstream fetch failed（地址或网络问题）")
	}

	rewritten, _, err := clashcfg.ApplyRewrite(string(result.Body), rewriteOptions(nil))
	if err != nil {
		return nil, errors.New("改写失败：" + err.Error())
	}

	names, err := clashcfg.ProxyNames(rewritten)
	if err != nil {
		return nil, errors.New("上游配置不是合法的 Clash YAML")
	}

	return names, nil
}

// nodeLookupErrorText 把底层错误翻成站长能看懂的一句话。
//
// 直接抛 "context deadline exceeded" 没人看得懂，也不告诉人该干什么。
func nodeLookupErrorText(err error) string {	if err == nil {
		return ""
	}

	message := err.Error()

	if strings.Contains(message, context.DeadlineExceeded.Error()) ||
		strings.Contains(message, "context canceled") ||
		strings.Contains(message, "i/o timeout") ||
		strings.Contains(message, "Client.Timeout") {
		return "拉取上游超时（地址不通、被限速，或只接受特定 UA）。可以先留空，等上游恢复再回来勾。"
	}

	return "upstream fetch failed：" + message
}

// realNodeNames 去掉信息伪节点（「剩余流量：179.3 GB」「套餐到期：2026-11-25」这类）。
//
// 上游会往配置里塞自己的信息节点，它们在外观上与普通 proxy 一模一样 ——
// 不滤掉的话，站长会在勾选列表里看到一堆可以勾的"剩余流量"，而勾它毫无意义
// （下发给客户端时这些节点由我们自己重新注入，上游那份会被清掉）。
//
// 判定复用下发给客户端时的同一个函数（config.go 的清理逻辑用的也是它），
// 避免两边标准不一致：一边清、一边列，站长永远搞不清为什么勾了没效果。
func realNodeNames(names []string) []string {
	out := make([]string, 0, len(names))

	for _, name := range names {
		if singbox.IsInfoNodeName(name) {
			continue
		}

		out = append(out, name)
	}

	return out
}

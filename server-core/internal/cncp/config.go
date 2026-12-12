package cncp

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/cupzz/cncp-server/internal/clashcfg"
	"github.com/cupzz/cncp-server/internal/cncpcrypto"
	"github.com/cupzz/cncp-server/internal/singbox"
	"github.com/cupzz/cncp-server/internal/store"
	"github.com/cupzz/cncp-server/internal/upstream"
)

// ConfigRequest 是 `/api/v1/config` 的请求体。
type ConfigRequest struct {
	DeviceID string `json:"deviceId"`
	PlanID   string `json:"planId"`
	Nonce    string `json:"nonce"`
	TS       int64  `json:"ts"`
	Format   string `json:"format"`
	Node     string `json:"node"`
	Mode     string `json:"mode"`
}

// ConfigResponse 是密文信封。
//
// 字段名与协议文档一致，一个都不能改 —— 客户端按这些名字取值。
type ConfigResponse struct {
	Alg         string   `json:"alg"`
	Info        string   `json:"info"`
	DeviceID    string   `json:"deviceId"`
	PlanID      string   `json:"planId"`
	EphPub      string   `json:"ephPub"`
	IV          string   `json:"iv"`
	Tag         string   `json:"tag"`
	Ciphertext  string   `json:"ciphertext"`
	ConfigHash  string   `json:"configHash"`
	IssuedAt    int64    `json:"issuedAt"`
	ExpiresAt   int64    `json:"expiresAt"`
	NodeCount   int      `json:"nodeCount"`
	ProxyNames  []string `json:"proxyNames"`
	AppliedNode string   `json:"appliedNode"`
	AppliedMode string   `json:"appliedMode"`
	// Format 明确告诉客户端拿到的是 clash 还是 singbox。
	// 客户端不该靠"能不能 json_decode 成功"去猜格式 —— 那个假设太脆弱。
	Format string `json:"format"`
	// ServerTime 供客户端校准时钟。取配置时的 ts 参与防重放，
	// 客户端时钟偏太多会一直拿到 timestamp_skew 而不是一个能看懂的原因。
	ServerTime int64 `json:"serverTime"`
}

// Config 生成并加密一份配置。
//
// ===========================================================================
// 校验顺序**不能变**（协议文档第 3.5 节）
// ===========================================================================
// 任一条不过就拒绝，而且**必须先校验再解密/拉上游**。顺序错了会有两个后果：
//
//   - 先拉上游后校验套餐：一个已到期的账号仍然能让我们去打上游接口，
//     既浪费带宽，又让上游看到异常流量
//   - 先解密后校验设备：一台被封禁的设备仍然能让服务端做完整的工作，
//     而它的响应最终会被丢弃 —— 白做的同时还留下了可探测的时序差异
func (s *Service) Config(ctx context.Context, session *Session, request ConfigRequest) (ConfigResponse, error) {
	now := time.Now().Unix()

	// 记下总耗时。
	//
	// ===========================================================================
	// 为什么这条日志值得加
	// ===========================================================================
	// 「连接慢」是站长最常收到、也最难查的一类反馈 —— 慢可能发生在
	// 客户端、服务端、上游、内核启动任何一环，而用户只会说"很慢"。
	//
	// 有了这个数字，"是我们慢还是你那边慢"就一眼能看出来：
	//   · 这里几百毫秒以内  → 服务端没问题，去查客户端和内核
	//   · 这里一两秒以上    → 看同一行里的 upstream 字段（是缓存命中还是真去取了）
	started := time.Now()

	// ---- 1) 设备归属 ----
	if request.DeviceID != session.Device.DeviceID {
		return ConfigResponse{}, FailWith(CodeForbidden, "The requested device does not match the signed-in device.")
	}

	// ---- 2) 设备状态 ----
	if session.Device.Status != "active" {
		if session.Device.Status == "blocked" {
			return ConfigResponse{}, FailWith(CodeDeviceNotActive, "This device has been banned.")
		}

		return ConfigResponse{}, Fail(CodeDeviceNotActive)
	}

	// ---- 2.5) 取配置限速（按设备）----
	//
	// 挡批量抓取配置：正常客户端约 2 分钟一次，这里给 6 次/分钟。
	if err := s.checkConfigRate(session.Device.DeviceID); err != nil {
		return ConfigResponse{}, err
	}
	s.recordConfigFetch(session.Device.DeviceID)

	// ---- 3) 时间戳 ----
	if request.TS == 0 {
		return ConfigResponse{}, FailWith(CodeInvalidRequest, "Timestamp missing.")
	}
	skew := now - request.TS
	if skew < 0 {
		skew = -skew
	}
	if skew > int64(TimestampSkew.Seconds()) {
		return ConfigResponse{}, FailWith(CodeInvalidRequest, "Your clock deviates too much from the server. Please sync your system time.")
	}

	// ---- 4) nonce 防重放 ----
	nonce := strings.TrimSpace(request.Nonce)
	if len(nonce) < 16 || len(nonce) > 64 {
		return ConfigResponse{}, FailWith(CodeInvalidRequest, "Invalid nonce format.")
	}
	for _, r := range nonce {
		if !isHexDigit(r) {
			return ConfigResponse{}, FailWith(CodeInvalidRequest, "Invalid nonce format.")
		}
	}

	fresh, err := s.store.ConsumeNonce(nonce, session.Account.AccountID, now)
	if err != nil {
		return ConfigResponse{}, Wrap(CodeInternalError, err)
	}
	if !fresh {
		return ConfigResponse{}, FailWith(CodeInvalidRequest, "The request has expired. Please retry.")
	}

	// ---- 5) 套餐 ----
	planID := strings.TrimSpace(request.PlanID)
	if planID == "" {
		return ConfigResponse{}, FailWith(CodeInvalidRequest, "Please select a plan.")
	}

	plan, err := s.store.AccountPlanByGrant(session.Account.AccountID, planID)
	if errors.Is(err, store.ErrNotFound) {
		// ⚠️ 「一个套餐都没有」与「指定的这条不存在」必须是**不同的错误码**。
		//
		// 两者的用户动作完全不同：前者是"还没给你开通，去联系站长"，
		// 后者是"你选的这条被撤销了/客户端缓存过期了，刷新一下"。
		// 都用 not_found 的话，新注册用户会看到"套餐不存在"，
		// 于是来问"我明明还没开通，为什么说我的套餐不存在"。
		//
		// 现有 PHP 实现就是这个区分（见 ClientApi::config()）。
		own, countErr := s.store.AccountPlans(session.Account.AccountID)
		if countErr == nil && len(own) == 0 {
			return ConfigResponse{}, Fail(CodeNoPlan)
		}

		return ConfigResponse{}, FailWith(CodeNotFound, "The plan does not exist or has been revoked.")
	}
	if err != nil {
		return ConfigResponse{}, Wrap(CodeInternalError, err)
	}

	// 邀请奖励加进这一份套餐。
	//
	// ⚠️ 必须在**取配置这条路径上**加：节点名里的「剩余流量：xxx」
	// 和「套餐到期：xxxx-xx-xx」就是从 plan 里算的。不加的话，
	// 用户会看到"网页说我还有 15G 邀请奖励，节点名里却写 100G 已用完"——
	// 两个数字打架，而且他没有任何办法判断哪个对。
	totals, err := s.store.RewardTotals(session.Account.AccountID)
	if err != nil {
		return ConfigResponse{}, Wrap(CodeInternalError, err)
	}
	adjusted := store.ApplyRewards(*plan, totals)
	plan = &adjusted

	// 顺带刷新一次用量观测时间。真实用量由取配置时的上游响应更新，
	// 这里只是标记"这条套餐今天被用过"。
	activeDevices, err := s.store.ActiveDeviceCount(session.Account.AccountID)
	if err != nil {
		return ConfigResponse{}, Wrap(CodeInternalError, err)
	}
	if reason := denyReason(*plan, session.Device, activeDevices, now); reason != nil {
		return ConfigResponse{}, denyToError(*reason)
	}

	// ---- 6) 在线人数上限：满了就排队（见 queue.go） ----
	//
	// 放在这里而不是登录处：真正的"连接"发生在取配置这一刻。
	// 已经在线的设备永远放行，所以这条只会挡住**新进来**的设备。
	if queued := s.AdmitToOnline(session, time.Unix(now, 0)); queued != nil {
		return ConfigResponse{}, queued
	}

	// ---- 6) 拉上游并生成配置 ----
	body, proxyNames, err := s.buildConfig(ctx, *plan)
	if err != nil {
		return ConfigResponse{}, err
	}

	// ---- 7) 应用客户端的选择 ----
	selection, err := clashcfg.ApplyClientSelection(body, request.Node, request.Mode)
	if err != nil {
		if clashcfg.IsSelectionInputError(err) {
			return ConfigResponse{}, FailWith(CodeInvalidRequest, err.Error())
		}

		return ConfigResponse{}, Wrap(CodeInternalError, err)
	}
	body = selection.Body

	// ---- 节点使用统计（1.3.26）----
	// 客户端指定了具体节点（含自动选择解析出的节点）→ 计一次"被选中"。
	// 空节点名 = 内核 url-test 自选，无法归因到节点，不计数。
	if selection.Node != "" {
		nowTime := time.Now()
		if err := s.store.RecordNodeUsage(
			selection.Node, nowTime.Format("2006-01-02"), nowTime.Unix()); err != nil {
			slog.Warn("stats: failed to record node usage", "node", selection.Node, "error", err)
		}
	}

	// 选择之后再取一次节点名：改写可能增删了节点，
	// 而客户端下拉框必须与**最终下发的内容**一致。
	if updated, err := clashcfg.ProxyNames(body); err == nil {
		proxyNames = updated
	}

	// ---- 8) 网关中继（可选）----
	//
	// 放在"选择"之后、"格式转换"之前：
	//   · 在之后：用户选的节点名先被校验过，网关入口沿用同一批名字；
	//   · 在之前：sing-box 转换要作用在最终配置上，vmess 入口它一样认。
		// ---- 9) 格式转换 ----
	//
	// ⚠️ 顺序：选择 → 转换。`ConfigSelector` 认的是 Clash 的
	// proxy-groups / rules 结构，作用在 Clash YAML 上；先转换就改不动了。
	//
	// 这个顺序踩过坑：早先的实现限定 `format === 'clash'` 才做选择，
	// 于是**安卓端（用 singbox 格式）完全用不了自选节点**，
	// 而服务端 meta 却声称支持 —— 客户端界面上有下拉框，选了没反应。
	format := strings.ToLower(strings.TrimSpace(request.Format))
	if format == "" {
		format = "clash"
	}

	switch format {
	case "clash":
		// 已经是 Clash，直接用

	case "singbox", "sing-box":
		converted, err := singbox.Convert(body)
		if err != nil {
			slog.Error("sing-box config conversion failed",
				"account", session.Account.AccountID,
				"plan", planID,
				"error", err,
			)

			// 用 invalid_request 还是 internal_error？
			// 取决于原因在谁那边：不支持某个节点协议是**上游内容**的问题，
			// 用户重试也没用，但也不是服务端故障 —— 报 502 让客户端提示
			// "订阅源暂时不可用"最贴近事实。
			return ConfigResponse{}, Wrap(CodeUpstreamError, err)
		}

		for _, warning := range converted.Warnings {
			slog.Warn("sing-box conversion warning", "warning", warning, "plan", planID)
		}

		body = converted.Config

		// sing-box 里没有信息伪节点（它们不是真节点），
		// 所以给客户端看的节点列表要去掉这两个名字 ——
		// 否则用户会在安卓上下拉选到一个 sing-box 里不存在的"节点"。
		proxyNames = filterInfoNodeNames(proxyNames)

	default:
		return ConfigResponse{}, FailWith(CodeInvalidRequest,
			fmt.Sprintf("The server does not support config format %q.", format))
	}

	// ---- 9) 加密 ----
	devicePublicKey, err := cncpcrypto.DecodePublicKey(session.Device.PublicKey)
	if err != nil {
		return ConfigResponse{}, Wrap(CodeInternalError,
			fmt.Errorf("Failed to parse the device public key (deviceId=%s): %w", session.Device.DeviceID, err))
	}

	envelope, err := cncpcrypto.SealForDevice(body, devicePublicKey)
	if err != nil {
		return ConfigResponse{}, Wrap(CodeInternalError, err)
	}

	hash := sha256.Sum256([]byte(body))

	slog.Info("config delivered",
		"account", session.Account.AccountID,
		"device", session.Device.DeviceID,
		"plan", planID,
		"format", format,
		"nodes", len(proxyNames),
		"bytes", len(body),
		"configHash", hex.EncodeToString(hash[:])[:8],
		"node", selection.Node,
		"mode", selection.Mode,
		// 服务端这一段花了多久。见函数开头对这条日志的说明：
		// 「连接慢」的排查完全依赖它。
		"耗时", time.Since(started).Round(time.Millisecond),
	)

	return ConfigResponse{
		Alg:         AlgName,
		Info:        cncpcrypto.HKDFInfoConfig,
		DeviceID:    session.Device.DeviceID,
		PlanID:      planID,
		EphPub:      envelope.EphPub,
		IV:          envelope.IV,
		Tag:         envelope.Tag,
		Ciphertext:  envelope.Ciphertext,
		ConfigHash:  hex.EncodeToString(hash[:]),
		IssuedAt:    now,
		ExpiresAt:   now + 120,
		NodeCount:   len(proxyNames),
		ProxyNames:  proxyNames,
		AppliedNode: selection.Node,
		AppliedMode: selection.Mode,
		Format:      format,
		ServerTime:  now,
	}, nil
}

// buildConfig 拉上游 → 改写 → 注入信息节点。
// buildConfigOptions 是 buildConfigOpt 的可选行为。
//
// 为什么需要它：外部开发者 API 的两个动作与「客户端取配置」**只有三点不同**，
// 而其余（拉上游、改写、清信息节点、套餐黑白名单）必须一模一样。
// 把差异收成参数，两条路径就共用同一套实现 —— 否则迟早出现
// "客户端看到的节点和 API 看到的不一样"，而那种分叉极难发现。
type buildConfigOptions struct {
	// ttl 是上游缓存有效期。<= 0 表示**关闭缓存**（每次都真去拉上游）——
	// 外部 API 的「刷新节点」用它。
	ttl time.Duration
	// recordConnection 决定这次成功下发要不要计入「连接次数」（公开统计口径）。
	// 只有真正的「取配置/开始连接」才该计数；看一眼节点列表不算连接。
	recordConnection bool
	// injectInfo 决定要不要注入「剩余流量 / 套餐到期」两个信息节点。
	// 它们不是真节点，列节点清单时不该混进去。
	injectInfo bool
}

// buildConfig 拉上游 → 改写 → 注入信息节点（客户端取配置的原有路径）。
func (s *Service) buildConfig(ctx context.Context, plan store.AccountPlan) (string, []string, error) {
	return s.buildConfigOpt(ctx, plan, buildConfigOptions{
		ttl:              s.upstreamCacheTTL(),
		recordConnection: true,
		injectInfo:       true,
	})
}

// buildConfigOpt 是带选项的配置构建（见 buildConfigOptions）。
func (s *Service) buildConfigOpt(ctx context.Context, plan store.AccountPlan, opts buildConfigOptions) (string, []string, error) {
	source, err := s.resolveConfigSource(plan)
	if err != nil {
		return "", nil, err
	}

	userAgent := source.Upstream.UserAgent
	if source.Profile != nil && source.Profile.UserAgent != "" {
		userAgent = source.Profile.UserAgent
	}

	result, err := s.fetchUpstream(ctx, source, userAgent, opts.ttl)
	if err != nil {
		slog.Warn("upstream fetch failed",
			"upstream", source.Upstream.Name,
			"error", err,
		)

		// 上游地址本身不记进日志 —— 它通常带 token。
		return "", nil, Fail(CodeUpstreamError)
	}

	// 截断的订阅是**半份配置**：交给 YAML 解析会得到"合法但不完整"的结果，
	// 用户莫名其妙少一批节点，而没有任何错误。宁可明确失败。
	if result.Truncated {
		slog.Error("upstream response exceeds size limit; treated as failure", "upstream", source.Upstream.Name)

		return "", nil, Fail(CodeUpstreamError)
	}

	body := string(result.Body)

	// 记录上游报的用量（best-effort，失败不影响下发）
	s.recordUsage(plan, result.Header)

	// ---- 节点改写 ----
	rewritten, rewriteResult, err := clashcfg.ApplyRewrite(body, rewriteOptions(source.Profile))
	if err != nil {
		slog.Error("upstream config rewrite failed",
			"upstream", source.Upstream.Name,
			"error", err,
		)

		return "", nil, Wrap(CodeUpstreamError, err)
	}
	body = rewritten
	if rewriteResult.RemovedProxies > 0 || rewriteResult.RemovedGroups > 0 {
		slog.Info("upstream nodes rewritten",
			"upstream", source.Upstream.Name,
			"removedProxies", rewriteResult.RemovedProxies,
			"removedGroups", rewriteResult.RemovedGroups,
		)
	}

	// ---- 清掉上游自带的信息节点 ----
	//
	// 无条件执行，不看改写档案怎么配的：那些节点的数字是**上游账号的**
	// （站长的批发额度、跟上游的结算日），发给用户既误导又等于摊开成本结构。
	// 见 upstreamInfoNodePatterns 的说明。
	body, removedInfoNodes, err := clashcfg.StripProxiesMatching(body, upstreamInfoNodePatterns)
	if err != nil {
		// 清理失败不该让用户取不到配置，但要说出来。
		slog.Warn("failed to clean upstream info nodes; delivering config as-is", "error", err)
	} else if len(removedInfoNodes) > 0 {
		slog.Info("removed upstream's own info nodes",
			"upstream", source.Upstream.Name,
			"nodes", strings.Join(removedInfoNodes, " / "),
		)
	}

	// ---- 套餐级节点黑白名单（1.3.26）----
	//
	// 在信息节点注入**之前**过滤：注入的"剩余流量/到期时间"是本地伪造的
	// 节点，不该被白名单误伤。过滤对象是**套餐模板**上的两份名单
	// （plans.allowed_nodes / blocked_nodes，后台套餐表单可编辑）：
	//   · 白名单非空 = 该套餐只出现这些节点；
	//   · 黑名单 = 这些节点移除（拥有最终否决权，白名单也拦不住）。
	// 名单实时读模板 —— 站长改了名单，用户下次取配置就生效，无需发版。
	if plan.FromPlanTemplate && plan.PlanID != 0 {
		if template, err := s.store.PlanByName(strconv.FormatInt(int64(plan.PlanID), 10)); err == nil {
			body = s.applyPlanNodeFilter(body, *template, plan, source.Upstream.ID, source.Upstream.Name)
		}
	}

	// ---- 注入信息节点 ----
	//
	// 只有「取配置/开始连接」才注入：它们是给客户端界面显示"剩余流量 /
	// 套餐到期"两行字用的伪节点，不是真节点。列节点清单时（API 的
	// 「查询可用节点」）注入它们等于往清单里塞两个连不上的假节点。
	if opts.injectInfo {
		showTraffic := true
		showExpire := true
		if source.Profile != nil {
			showTraffic = source.Profile.ShowTrafficNode
			showExpire = source.Profile.ShowExpireNode
		}

		body, err = clashcfg.InjectInfoNodes(body, clashcfg.InfoNodeOptions{
			ShowTraffic: showTraffic,
			ShowExpire:  showExpire,
			TrafficText: trafficText(plan),
			ExpireText:  expireText(plan),
		})
		if err != nil {
			// 信息节点是锦上添花，注入失败不该让用户取不到配置 ——
			// 但要说出来，否则"用户看不到流量"会被当成客户端的问题排查很久。
			slog.Warn("info-node injection failed; delivering config without the info node", "error", err)
		}
	}

	names, err := clashcfg.ProxyNames(body)
	if err != nil {
		return "", nil, Wrap(CodeUpstreamError, err)
	}
	if len(names) == 0 {
		return "", nil, FailWith(CodeUpstreamError, "No usable nodes in the upstream. Please try again later.")
	}

	// 每次成功config delivered = 一次“连接”（用于公开统计）。
	// 记数失败不该阻断取配置，但不能静默吞掉：过去 app_stats 表在新库上缺失时，
	// 一行 "_ = " 让全站统计永久失效且没有任何日志，排查成本极高。
	if opts.recordConnection {
		if err := s.store.RecordConnection(time.Now()); err != nil {
			slog.Warn("failed to record the connection count", "error", err)
		}
	}

	return body, names, nil
}

// applyPlanNodeFilter 按套餐的节点筛选模板 + 节点黑白名单过滤配置。
//
// 顺序：先白名单（非空时只保留匹配的），再黑名单（移除匹配的）——
// 黑名单拥有最终否决权。两步都复用 clashcfg 的过滤原语，
// 分组成员引用会被同步修复（否则 mihomo 拒绝启动）。
//
// 两层名单的来源不同，先模板后套餐自己的：
//
//	筛选模板（node_filters）  按上游分别筛：A 上游留香港、B 上游留日本
//	套餐名单（allowed/blocked）这个套餐的通用名单，所有上游一样
//
// 任一为空就跳过那一层。筛选模板优先用**分配给用户时的快照**
// （plan.NodeFilterID），没有快照才回退模板当前值 —— 与改写档案同一条规矩：
// 站长改模板不该悄悄改变已售出套餐的内容。
//
// 任何一步失败都**保留当前状态**继续走：名单过滤是增强功能，
// 不能因为一条写坏的通配符让用户取不到配置。
func (s *Service) applyPlanNodeFilter(
	body string,
	template store.Plan,
	plan store.AccountPlan,
	upstreamID int64,
	upstreamName string,
) string {
	filterID := template.NodeFilterID
	if plan.NodeFilterID != nil {
		filterID = plan.NodeFilterID
	}

	if filterID != nil && *filterID > 0 {
		matcher, err := s.store.NodeFilterFor(*filterID, upstreamID)
		if err != nil {
			slog.Warn("node filter template read failed; skipped",
				"plan", template.Name,
				"filterId", *filterID,
				"upstream", upstreamName,
				"error", err,
			)
		} else if !matcher.Empty() {
			body = s.applyNodeListFilter(body, matcher.Allow, matcher.Block,
				"筛选模板 "+matcher.FilterName, upstreamName, template.Name)
		}
	}

	allowed := parseNodeList(template.AllowedNodes)
	blocked := parseNodeList(template.BlockedNodes)

	return s.applyNodeListFilter(body, allowed, blocked, "套餐名单", upstreamName, template.Name)
}

// applyNodeListFilter 是名单过滤的公共实现：先白名单后黑名单。
//
// sourceName 只用于日志，让站长能看出"这一刀是谁砍的"——
// 筛掉了节点而不知道是模板还是套餐名单干的，会排查很久。
func (s *Service) applyNodeListFilter(
	body string,
	allowed []string,
	blocked []string,
	sourceName string,
	upstreamName string,
	planName string,
) string {
	if len(allowed) == 0 && len(blocked) == 0 {
		return body
	}

	if len(allowed) > 0 {
		kept, removed, err := clashcfg.KeepProxiesMatching(body, allowed)

		switch {
		case err != nil:
			slog.Warn("node whitelist filtering failed; skipped",
				"source", sourceName,
				"plan", planName,
				"upstream", upstreamName,
				"error", err,
			)
		case proxylessConfig(kept):
			// 白名单里一条都没命中这条上游的节点 —— 说明这份名单不是给它准备的。
			// 套餐的 allowed_nodes 是**跨上游共用**的一张名字表，站长在套餐页
			// 勾的往往是某一条线路的节点；照常套用到别的线路，就会把那条线路
			// 清空（用户看到"选了 A 的节点，B 的节点全没了"）。
			// 所以这里直接跳过：命不中就保留原样，命中几成就留几个。
			slog.Warn("node whitelist matches none of this upstream's nodes; skipped (otherwise the line would be emptied)",
				"source", sourceName,
				"plan", planName,
				"upstream", upstreamName,
				"allowedCount", len(allowed),
			)
		default:
			body = kept
			slog.Info("node whitelist applied",
				"source", sourceName,
				"plan", planName,
				"upstream", upstreamName,
				"allowedCount", len(allowed),
				"removed", len(removed),
			)
		}
	}

	if len(blocked) > 0 {
		kept, removed, err := clashcfg.StripProxiesMatching(body, blocked)
		if err != nil {
			slog.Warn("node blacklist filtering failed; skipped",
				"source", sourceName,
				"plan", planName,
				"upstream", upstreamName,
				"error", err,
			)
		} else {
			body = kept
			if len(removed) > 0 {
				slog.Info("node blacklist applied",
					"source", sourceName,
					"plan", planName,
					"upstream", upstreamName,
					"removed", strings.Join(removed, " / "),
				)
			}
		}
	}

	return body
}

// proxylessConfig 判断一段 Clash 配置里是不是一个代理节点都没有了。
//
// 只有在这里值得区分：白名单全部不命中时 KeepProxiesMatching 会把 proxies
// 清空，那和"站长真的要一个节点都不给"看起来一样，但前者几乎总是误配。
// 调用点在注入信息节点之前，所以此时 proxies 里只有真实节点。
func proxylessConfig(yamlText string) bool {
	names, err := clashcfg.ProxyNames(yamlText)
	if err != nil {
		return false
	}

	return len(names) == 0
}

// recordUsage 从上游响应头里取用量，算出**这条套餐自己的**已用量并存下来。
//
// ===========================================================================
// 为什么要减一个基线（这一条写错过，是个真 bug）
// ===========================================================================
// 上游的 `subscription-userinfo` 报的是**整条线路**的累计用量：那家机场的
// 所有用户、所有订阅共享同一个数字。今天实测是 66 GB。
//
// 直接把它当成"这位用户用了多少"的后果：
//
//	一条 1 GB 的试用套餐，第一次取配置就显示已用 66 GB → 立刻判定超额
//	一条 250 GB 的套餐，会被**别人**的流量挤爆
//
// 现有 PHP 实现的算法是 `已用 = 上游累计 - 基线`，基线在首次观测时
// 记成当时的累计值（见 AccessControl::assertAllowed）。这里照做。
//
// 基线按 **grant** 记（而不是按设备）：同一条套餐可能被用户的多台设备
// 取配置，按设备记会让每台设备各自重新领一份额度。
func (s *Service) recordUsage(plan store.AccountPlan, header map[string][]string) {
	raw := firstHeader(header, "subscription-userinfo")
	if raw == "" {
		return
	}

	values := upstream.ParseUserInfo(raw)

	used := values["upload"] + values["download"]
	total := values["total"]
	// 上游没报 total 时用套餐自己的上限兜底（total=0 表示不限）
	if total == 0 {
		total = plan.TrafficLimitBytes
	}

	if used == 0 && total == 0 {
		return
	}

	now := time.Now().Unix()
	key := usageKeyForGrant(plan.GrantID)

	// 基线：首次观测记成当前累计；上游重置统计（用量倒退）时重新取。
	baseline := used
	if previous, err := s.store.LinkUsageFor(key); err == nil {
		if used >= previous.BaselineBytes {
			baseline = previous.BaselineBytes
		}
	} else if !errors.Is(err, store.ErrNotFound) {
		slog.Warn("failed to read the plan usage baseline; starting a new one",
			"grantId", plan.GrantID, "error", err)
	}

	own := used - baseline
	if own < 0 {
		own = 0
	}

	if err := s.store.UpsertLinkUsage(store.LinkUsage{
		Slug:           key,
		BaselineBytes:  baseline,
		LastTotalBytes: total,
		LastUsedBytes:  own,
		LastSeenAt:     now,
	}); err != nil {
		slog.Warn("failed to write plan usage baseline", "grantId", plan.GrantID, "error", err)
	}

	// ⚠️ 这里**不再**写 account_plans.last_used_bytes。
	//
	// own = 上游累计 − 基线，看上去像"这个人的用量"，实际上不是：上游报的是
	// 整条线路**所有账号共享**的累计值，基线只在首次观测时固定一次。之后的
	// 增长来自别人，却全额算进这条 grant —— 线上实测免费套餐（本应不限）
	// 名下 grant 的已用量被推到 2 TB，用户只用了 8 MB 却提示流量耗尽。
	//
	// 个人用量现在只认客户端心跳上报（cncp/heartbeat.go → store.AddGrantUsage）。
	// 下面 recordLineUsage 记的 used 才是这条线路的准确累计。

	// 线路级快照：**这是准确的那个**（上游报的就是整条线路的累计）。
	//
	// 注意这里传的是 `used`（线路累计）而**不是** `own` ——
	// own 是"线路累计 − 基线"，它只有在"这个账号独占这条线路"时才等于账号用量，
	// 而本站一条线路服务全部账号。把 own 当账号用量记下来就会得到
	// "每个账号都用了 800 GB"这种数字（线上实测过）。
	s.recordLineUsage(plan.UpstreamID, used, total, now)

	s.recordDailyUsage(plan.AccountID, now)
}

// recordLineUsage 记一次线路级每日用量快照。
func (s *Service) recordLineUsage(upstreamID *int64, used, total int64, now int64) {
	if upstreamID == nil || *upstreamID <= 0 {
		return
	}

	day := time.Now().Format("2006-01-02")

	if err := s.store.RecordUpstreamDaily(*upstreamID, used, total, day, now); err != nil {
		slog.Warn("stats: failed to write daily line usage", "upstreamId", *upstreamID, "error", err)
	}
}

// recordDailyUsage 把账号当前的**累计**用量记进"每日快照"（后台统计用）。
//
// ===========================================================================
// 为什么挂在这里（观测用量之后），而不是定时任务
// ===========================================================================
// 因为"用量"这个数字只在**取配置**时才从上游拿得到（在响应头里）。
// 定时任务去扫的话，它并没有更新的数据来源，只能把旧数字再写一遍 ——
// 白白多出一堆查询，还可能把"已经观测到的增量"重复计入。
//
// 所以：观测到就记一笔。用户没取配置 = 没观测 = 那天没有新增，这是对的。
//
// ⚠️ 失败只记日志：统计是**旁路**功能，不能因为它出错就让用户取不到配置。
// 这一条很重要 —— recordUsage 是在取配置的关键路径上被调用的。
func (s *Service) recordDailyUsage(accountID string, now int64) {
	if accountID == "" {
		return
	}

	used, err := s.store.AccountUsedBytes(accountID)
	if err != nil {
		slog.Warn("stats: failed to read the account's cumulative usage", "account", accountID, "error", err)

		return
	}

	// 用**服务器本地日期**：站长看到的"每天"是本地的每天，
	// 与 store 里 RegistrationSeries 的 date(...,'localtime') 必须一致。
	day := time.Now().Format("2006-01-02")

	if err := s.store.RecordDailyUsage(accountID, used, day, now); err != nil {
		slog.Warn("stats: failed to write daily usage", "account", accountID, "error", err)
	}
}

// usageKeyForGrant 是套餐在用量表里的键。
//
// `link_usage` 的主键是一段文本，公开订阅用 slug，套餐用 `grant:` 前缀 ——
// 前缀保证两者永远不可能撞上（slug 的字符集是 `[a-z0-9_-]`，含不了冒号）。
func usageKeyForGrant(grantID string) string {
	return "grant:" + grantID
}

func firstHeader(header map[string][]string, key string) string {
	for name, values := range header {
		if strings.EqualFold(name, key) && len(values) > 0 {
			return values[0]
		}
	}

	return ""
}

// trafficText 生成"剩余流量：xxx"文案，对应现有实现的 InfoNodeInjector。
func trafficText(plan store.AccountPlan) string {
	if plan.TrafficLimitBytes <= 0 {
		return "剩余流量：不限"
	}

	remaining := plan.TrafficLimitBytes - plan.LastUsedBytes
	if remaining < 0 {
		remaining = 0
	}

	return "剩余流量：" + formatBytes(remaining)
}

// expireText 生成"套餐到期：xxxx-xx-xx"文案。
func expireText(plan store.AccountPlan) string {
	if plan.ExpiresAt <= 0 {
		return "套餐到期：未设置"
	}

	return "套餐到期：" + time.Unix(plan.ExpiresAt, 0).UTC().Format("2006-01-02")
}

// formatBytes 把字节数格式化成人能读的形式。
//
// 与 PHP 的 `format_bytes()` 保持一致的取整方式（两位小数），
// 因为这两个字符串会出现在**节点名**里，而节点名是客户端界面上的一行字 ——
// 换了格式用户会以为流量统计变了。
func formatBytes(bytes int64) string {
	if bytes < 0 {
		return "不限"
	}

	const unit = 1024
	if bytes < unit {
		return fmt.Sprintf("%d B", bytes)
	}

	units := []string{"KB", "MB", "GB", "TB", "PB"}
	value := float64(bytes)
	index := -1
	for value >= unit && index < len(units)-1 {
		value /= unit
		index++
	}

	return fmt.Sprintf("%.2f %s", value, units[index])
}

// filterInfoNodeNames 从节点名列表里去掉信息伪节点。
//
// sing-box 里没有信息节点（它们转发成不了真实出站），
// 所以给安卓端看的列表必须是过滤后的 —— 否则用户在下拉框里选到
// "剩余流量：100 GB"，客户端把这个名字当节点名传回来，
// 服务端在选择校验时会因为"节点不在本次配置里"而拒绝，用户只看到一句
// "所选节点不存在"，完全猜不到原因。
func filterInfoNodeNames(names []string) []string {
	filtered := make([]string, 0, len(names))
	for _, name := range names {
		if singbox.IsInfoNodeName(name) {
			continue
		}
		filtered = append(filtered, name)
	}

	return filtered
}

// denyToError 把 denyReason 转成对应的协议错误。
func denyToError(reason string) error {
	switch reason {
	case "expired":
		return Fail(CodeAccountExpired)
	case "quota_exceeded":
		return Fail(CodeQuotaExceeded)
	case "stopped":
		return FailWith(CodeForbidden, "This plan has been discontinued.")
	case "maintenance":
		return FailWith(CodeForbidden, "This plan is under maintenance. Please try again later.")
	case "disabled":
		return FailWith(CodeForbidden, "This plan has been disabled.")
	case "device_not_active":
		return Fail(CodeDeviceNotActive)
	case "device_blocked":
		return FailWith(CodeDeviceNotActive, "This device has been banned.")
	default:
		return Fail(CodeForbidden)
	}
}

func isHexDigit(r rune) bool {
	return (r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F')
}

/* -------------------------------------------------------------- JSON 字段解析 */

// decodeStringList 把库里存的 JSON 数组解成 []string。
//
// 解析失败返回空切片而不是报错：这些字段是站长在后台填的，
// 一条格式不对的记录不该让**所有**用户都取不到配置。
// 但失败会记日志 —— 静默降级而不留痕迹是最难排查的一类问题。
func decodeStringList(raw string) []string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "[]" {
		return nil
	}

	var values []string
	if err := json.Unmarshal([]byte(trimmed), &values); err == nil {
		return values
	}

	// 兼容"每行一项"的文本写法（后台表单里更自然）
	var result []string
	for _, line := range strings.Split(trimmed, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			result = append(result, line)
		}
	}

	if len(result) == 0 {
		slog.Warn("failed to parse list field; ignored", "raw", truncateForLog(trimmed))
	}

	return result
}

// decodeStringMap 把库里存的 JSON 对象解成 map[string]string。
func decodeStringMap(raw string) map[string]string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "{}" {
		return nil
	}

	var values map[string]string
	if err := json.Unmarshal([]byte(trimmed), &values); err == nil {
		return values
	}

	// 兼容 `旧=新` 每行一项的文本写法
	result := map[string]string{}
	for _, line := range strings.Split(trimmed, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		old, replacement, found := strings.Cut(line, "=")
		if !found {
			continue
		}
		old = strings.TrimSpace(old)
		replacement = strings.TrimSpace(replacement)
		if old != "" {
			result[old] = replacement
		}
	}

	if len(result) == 0 {
		slog.Warn("failed to parse map field; ignored", "raw", truncateForLog(trimmed))

		return nil
	}

	return result
}

// truncateForLog 截断日志里的原始值。
//
// 这些字段理论上不含秘密，但日志是最容易泄露的地方 ——
// 截断到 100 字符能把"泄露一整份配置"变成"泄露一行"。
func truncateForLog(value string) string {
	if len(value) <= 100 {
		return value
	}

	return value[:100] + "…"
}

/* ---------------------------------------------------------------- 日志脱敏 */

// scrubRules 是错误上报内容的脱敏规则。
//
// ===========================================================================
// 为什么要"宁枉勿纵"
// ===========================================================================
// 上报内容来自客户端，可能是异常堆栈、网络错误、甚至一份被误打印的配置。
// 一旦上游地址泄露到日志里，就等于**配置泄露**——而日志的访问控制
// 通常比数据库松得多。
//
// 所以这里的取舍是：宁可把无害信息也打码（比如面板自己的域名），
// 也不要漏掉一条真地址。用户看日志时少看到几个域名，远好过节点被白用。
//
// 规则顺序有意义：**先删凭据再删主机**。反过来的话，
// URL 里的 `?token=xxx` 会先被主机规则改掉，token 就漏了。
var scrubRules = []struct {
	name    string
	pattern *regexp.Regexp
	replace string
}{
	{
		// 协议前缀里的凭据：https://user:pass@host
		name:    "URL 内嵌凭据",
		pattern: regexp.MustCompile(`(?i)([a-z][a-z0-9+.-]*://)[^/\s:@]+:[^/\s@]+@`),
		replace: "${1}<credentials>@",
	},
	{
		// 常见凭据参数
		name: "查询串里的凭据",
		pattern: regexp.MustCompile(
			`(?i)\b(token|access_token|api_key|apikey|key|secret|password|passwd|pwd|auth|signature|sig)=[^&\s"']+`),
		replace: "${1}=<redacted>",
	},
	{
		// UUID（vmess/vless 的用户 ID）
		name:    "UUID",
		pattern: regexp.MustCompile(`(?i)\b[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\b`),
		replace: "<uuid>",
	},
	{
		// 节点连接串 ss:// vmess:// trojan:// ...
		name:    "节点连接串",
		pattern: regexp.MustCompile(`(?i)\b(ss|ssr|vmess|vless|trojan|hysteria2?|tuic|snell)://[^\s"']+`),
		replace: "${1}://<node>",
	},
	{
		// Base64 长串（节点 URI 的载荷常常是 base64）
		name:    "base64 长串",
		pattern: regexp.MustCompile(`\b[A-Za-z0-9+/]{40,}={0,2}\b`),
		replace: "<base64>",
	},
	{
		// IPv4 与端口
		name:    "IPv4:端口",
		pattern: regexp.MustCompile(`\b\d{1,3}(?:\.\d{1,3}){3}(?::\d{1,5})?\b`),
		replace: "<ip>",
	},
	{
		// 域名（含端口）。放在 IP 之后，避免把 IP 再当域名处理一遍。
		name:    "域名",
		pattern: regexp.MustCompile(`(?i)\b(?:[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z]{2,}(?::\d{1,5})?\b`),
		replace: "<host>",
	},
	{
		// YAML / JSON 里的敏感键
		name: "配置字段",
		pattern: regexp.MustCompile(
			`(?i)\b(server|servername|sni|host|password|cipher|uuid|alterId|external-controller|secret)\s*[:=]\s*[^\s,}"']+`),
		replace: "${1}: <redacted>",
	},
	{
		// 64 位 hex（会话令牌、配置哈希）
		name:    "长 hex",
		pattern: regexp.MustCompile(`\b[0-9a-fA-F]{32,}\b`),
		replace: "<hex>",
	},
}

// ScrubReport 对客户端上报的内容做脱敏。
//
// 服务端**必须再做一次**，不能只依赖客户端：客户端可能是改过的版本，
// 也可能因为 bug 漏掉某条规则。日志里出现上游地址就等于配置泄露。
//
// ⚠️ 这里**不做长度截断**。曾经加过一个 4000 字节的上限，结果是：
// 接口按现有实现的契约收下 96 KB，然后悄悄扔掉 92 KB —— 站长打开后台
// 看到一份断在关键位置的日志，还以为是客户端只传了这么多。
// 存储量靠**保留最近 N 条**（见 store.TrimClientReports）控制，
// 而不是靠把每一条都截断。现有 PHP 实现也是这样：不截断，只留最近 500 条。
func ScrubReport(message string) string {
	result := message

	for _, rule := range scrubRules {
		result = rule.pattern.ReplaceAllString(result, rule.replace)
	}

	return result
}

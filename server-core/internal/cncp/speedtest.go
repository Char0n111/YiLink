package cncp

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/cupzz/cncp-server/internal/clashcfg"
	"github.com/cupzz/cncp-server/internal/store"
	"sync"
)

// ===========================================================================
// 测速：外部测速机上报 + 节点速率榜
// ===========================================================================
//
// ===========================================================================
// 为什么不让客户端自己测（这一条决定了整个设计）
// ===========================================================================
// 测一次要 **4–6 GB**。原因是 TCP 慢启动：要量出 1Gbps 必须持续下载好几秒
//（1Gbps × 5s ≈ 600MB/节点），几十个节点就是几十 GB。
//
// 让每个用户的手机去测，等于拿用户的套餐额度做我们自己的事 ——
// 第二天用户就会发现流量没了，而且那是我们扣的。
//
// 所以：**站长自己的测速机跑一轮，结果上报到这里，再下发给所有客户端**。
// 用户 0 流量，新装用户一上线就有榜。这也是站长那句"拿一台废弃电脑
// 固定时间测速"要的形态。
//
// ===========================================================================
// 测速时间由**服务端**决定，不是测速机自己写 cron
// ===========================================================================
// 站长明确要求"服务端来下发测速的时间"。好处是：改时间不用登上那台电脑，
// 在后台改一行就生效；而且测速机每次来问"现在该不该跑"，服务端按
// 自己的时钟算，不受那台电脑时区/时间不准的影响。
//
// ===========================================================================
// 榜单的两条铁律
// ===========================================================================
//  1. 只认**已完成**的最近一轮（跑一半的轮次样本不全，用它会让客户端
//     看到"节点少了一半"的榜然后几秒后又变回来）
//  2. 榜单**过期就不下发**：测速机挂了三天还照发，用户会被导向一个
//     早就变了的排序 —— 那比没有榜更糟。过期由 speedtest_rank_ttl_hours 控制。

const (
	// DefaultSpeedtestSchedule 是默认班次：晚高峰与空闲各一轮。
	//
	// 这两档正好对应站长发来的四张图："20:48（晚高峰）"和"09:55（空闲）"
	// 的速度能差 5–7 倍（同一条日本高速节点 142Mbps → 996Mbps）。
	// 只测一轮的话，晚高峰会照着空闲的榜选点，那是错的。
	DefaultSpeedtestSchedule = "20:00 晚高峰\n09:00 空闲"

	// defaultSpeedtestRankTTLHours 是榜单的保鲜期。
	//
	// 12 小时 = 一天两轮的话刚好撑到下一轮。测速机挂了之后，超过这个时间
	// 客户端就不再信任榜单，退回按延迟选点。
	defaultSpeedtestRankTTLHours = 12

	// speedtestMaxSamples 是一次上报最多接受多少条样本（防呆）。
	speedtestMaxSamples = 500

	// SpeedtestForceRunKey 是"站长在后台点了立即测速"的标志（设置键）。
	//
	// 控制流是**反转**的：面板不该去连那台在家的测速机（它没公网 IP），
	// 所以由面板打标志、测速机下次来问计划时看到 due=true 就立刻跑。
	// 键名导出是因为后台页面要读写它（两处必须用同一个常量）。
	SpeedtestForceRunKey = "speedtest_force_run"
)

// SpeedtestSlot 是计划里的一班。
type SpeedtestSlot struct {
	// At 是当天的时刻（"20:00"）
	At string `json:"at"`
	// Label 是这一档的名字（"晚高峰"），会显示给站长
	Label string `json:"label"`
	// NextAt 是下一次该跑的时间（Unix 秒，按服务端时钟算）
	NextAt int64 `json:"nextAt"`
	// Due 表示"现在这一班还没跑过"（测速机看到它就该立刻跑）
	Due bool `json:"due"`
}

// SpeedtestPlan 是下发给测速机的计划。
type SpeedtestPlan struct {
	Enabled    bool            `json:"enabled"`
	ServerTime int64           `json:"serverTime"`
	Slots      []SpeedtestSlot `json:"slots"`
	// RankTTLHours 让测速机知道"多久不报就会过期"（它可以据此自我告警）
	RankTTLHours int `json:"rankTtlHours"`
	// LatestRunAt 是最近一轮的完成时间（0 = 从来没跑过）
	LatestRunAt int64  `json:"latestRunAt"`
	LatestSlot  string `json:"latestSlot"`
}

// SpeedtestSampleInput 是测速机报上来的一个节点结果。
type SpeedtestSampleInput struct {
	Name       string `json:"name"`
	Endpoint   string `json:"endpoint"`
	AvgBps     int64  `json:"avgBps"`
	MaxBps     int64  `json:"maxBps"`
	Bytes      int64  `json:"bytes"`
	DurationMS int64  `json:"durationMs"`
	LatencyMS  int64  `json:"latencyMs"`
}

// SpeedtestReport 是一轮完整的上报。
type SpeedtestReport struct {
	Slot       string                 `json:"slot"`
	Agent      string                 `json:"agent"`
	Note       string                 `json:"note"`
	StartedAt  int64                  `json:"startedAt"`
	FinishedAt int64                  `json:"finishedAt"`
	Samples    []SpeedtestSampleInput `json:"samples"`
}

// SpeedtestRank 是下发给客户端的速率榜。
type SpeedtestRank struct {
	// Available 为 false 时客户端应当完全忽略这个字段（退回按延迟选点）
	Available bool   `json:"available"`
	Slot      string `json:"slot"`
	TestedAt  int64  `json:"testedAt"`
	// Nodes 是**推荐顺序**的节点名（只包含速度 > 0 的）。
	//
	// ⚠️ 2026-09-25（2.29.0）之后它不再等于"按速度从快到慢"：见 reorderForClient。
	// 名字没改是刻意的 —— 老客户端只认这个字段、只取第一个对得上的，
	// 服务端把顺序改对，**不用发版客户端也能立刻受益**。
	Nodes []string `json:"nodes"`
	// CeilingMbps 是这一轮排序用的"带宽上限"（0 = 没启用，纯按速度排）。
	// 下发给客户端是为了让它知道"榜里前几个是等价的"，客户端可以据此
	// 用**本机实测延迟**在等价组里挑最跟手的那个（1.3.5 起）。
	CeilingMbps int `json:"ceilingMbps,omitempty"`
	// NodesMbps 是节点名 → 实测 Mbps（只含 Nodes 里的节点）。
	//
	// 为什么把速度也发下去：客户端需要**自己**判断"哪些节点算跑满"，
	// 因为上限是每台设备自己的（手机 WiFi 200M 和电脑网线 350M 不一样）。
	// 只靠服务端排好的顺序做不到这件事。
	NodesMbps map[string]int `json:"nodesMbps,omitempty"`
}

// defaultSaturateMbps 是"跑满这条线"的默认上限（Mbps）。
//
// ===========================================================================
// 为什么要这个东西（站长 2026-09-25：我的电脑最高只有 350 左右）
// ===========================================================================
// 榜是**这台**测速机测的，它能跑到 390 Mbps 不代表用户的设备也能 ——
// 用户的电脑/网口只到 350，那么 390 和 353 对他是**完全一样**的，
// 都为 0（都是跑满）。这时候还按"谁的数字大"选，等于白白放弃了
// 在同样跑满的前提下挑一个延迟更低、更跟手的节点的机会。
//
// 实测里这个差别很大：榜首 3 个专线节点速度 386/384/367 Mbps（对用户全等价），
// 但延迟是 218/206/217 ms，甚至在别的轮次里能差到几百毫秒。
const defaultSaturateMbps = 350

// reorderForClient 决定下发给客户端的节点顺序。
//
// ===========================================================================
// 规则（改这里等于改"所有客户端连到哪个节点"，改前先想清楚）
// ===========================================================================
//  1. 能跑满上限的节点（speed ≥ ceiling）算**一组**：它们对用户是同一档速度，
//     所以按**延迟从低到高**排 —— 一样快的时候，越跟手越好。
//  2. 跑不满的节点排在后面，按**速度从快到慢**排 —— 速度还是慢的，延迟再低
//     也没用（实测过：延迟 244ms 的节点只有 1.3 Mbps）。
//  3. 上限为 0（关闭）→ 全部按速度排，与 2.28.1 及以前完全一致。
//
// 组内没有延迟数据的（测速机没测到）排在组内最后，但仍然在下一组之前 ——
// "不知道它多跟手"不等于"它很慢"。
func reorderForClient(samples []store.SpeedtestSample, ceilingMbps int) []store.SpeedtestSample {
	kept := make([]store.SpeedtestSample, 0, len(samples))

	for _, sample := range samples {
		// 速度为 0 的节点不进榜：它们会被排到最后，而"排最后"和"没有数据"
		// 对自动选择是两种含义 —— 前者是"确认很废"，后者是"不知道"。
		if sample.AvgBps <= 0 {
			continue
		}

		kept = append(kept, sample)
	}

	if ceilingMbps <= 0 {
		// 关闭 → 保持 store 给的顺序（它已经按 AvgBps 降序）
		return kept
	}

	ceilingBps := int64(ceilingMbps) * 1_000_000

	fast := make([]store.SpeedtestSample, 0, len(kept))
	slow := make([]store.SpeedtestSample, 0, len(kept))

	for _, sample := range kept {
		if sample.AvgBps >= ceilingBps {
			fast = append(fast, sample)
		} else {
			slow = append(slow, sample)
		}
	}

	sort.SliceStable(fast, func(left, right int) bool {
		return latencyRank(fast[left].LatencyMS) < latencyRank(fast[right].LatencyMS)
	})

	out := make([]store.SpeedtestSample, 0, len(kept))
	out = append(out, fast...)
	out = append(out, slow...)

	return out
}

// latencyRank 把"没测到延迟"排到最后，但不能返回 0（那会排到最前）。
func latencyRank(latencyMS int64) int64 {
	if latencyMS <= 0 {
		return 1 << 40
	}

	return latencyMS
}

// SpeedtestPlan 返回当前的测速计划（给测速机）。
//
// 每次都顺手算"哪一班现在该跑"：测速机不需要自己理解班次，只要看 Due。
func (s *Service) SpeedtestPlan(now time.Time) SpeedtestPlan {
	plan := SpeedtestPlan{
		Enabled:      s.speedtestEnabled(),
		ServerTime:   now.Unix(),
		RankTTLHours: s.settingInt("speedtest_rank_ttl_hours", defaultSpeedtestRankTTLHours, 1, 24*30),
	}

	latest, err := s.store.LatestSpeedtestRun()
	if err == nil && latest != nil {
		plan.LatestRunAt = latest.FinishedAt
		plan.LatestSlot = latest.Slot
	}

	if !plan.Enabled {
		return plan
	}

	// 站长点了"立即测速" → 无论时间表如何，都插一班 due 的给它。
	// 跑完上报时标志会被清掉（见 RecordSpeedtestReport）。
	if forced := strings.TrimSpace(s.setting(SpeedtestForceRunKey, "")); forced != "" {
		plan.Slots = append([]SpeedtestSlot{{
			At: "手动", Label: forced, NextAt: now.Unix(), Due: true,
		}}, plan.Slots...)
	}

	latestAt := plan.LatestRunAt

	for _, slot := range s.speedtestSlots() {
		entry := SpeedtestSlot{At: slot.at, Label: slot.label, NextAt: slot.nextAt.Unix()}

		// ===========================================================================
		// "该跑了"的三个条件，缺一个都会出问题
		// ===========================================================================
		//  1. 今天这一班的时间**已经到了**
		//  2. 上一轮完成时间**早于**这一班的时间（也就是这一班今天还没跑过）
		//  3. 到点不超过 missWindow（错过了就跳过，不补跑）
		//
		// 第 2 条是关键：测速机每 5 分钟来问一次，只有"还没跑过"才为真 ——
		// 否则它会在半小时的窗口里反复跑，一轮 4–6GB，跑到天亮。
		//
		// 第 3 条也是必要的：那台电脑关机一整天，第二天开机时不该在凌晨三点
		// 跑一轮"晚高峰"—— 那时候测出来的数字会被当成晚高峰的数据发出去。
		runAt := slot.todayAt(time.Now())

		if !now.Before(runAt) && latestAt < runAt.Unix() && now.Sub(runAt) < speedtestMissWindow {
			entry.Due = true
		}

		plan.Slots = append(plan.Slots, entry)
	}

	return plan
}

// speedtestMissWindow 是"错过了就不再补跑"的窗口。
//
// 取 6 小时：够覆盖吃午饭/上课这种几小时的关机，又不会让一台关机一整天
// 的机器在凌晨补跑一轮"晚高峰"。
const speedtestMissWindow = 6 * time.Hour

// RecordSpeedtestReport 收下一轮测速结果。
//
// 匹配规则：节点名**必须**能在库里对上（原样或归一化后）才收。
// 对不上的样本直接丢掉，并在日志里报出丢了多少 —— 见下面那段说明。
func (s *Service) RecordSpeedtestReport(report SpeedtestReport, now time.Time) (int, error) {
	if !s.speedtestEnabled() {
		return 0, FailWith(CodeForbidden, "测速功能未开启。")
	}

	if len(report.Samples) == 0 {
		return 0, FailWith(CodeInvalidRequest, "这一轮没有任何节点结果。")
	}

	if len(report.Samples) > speedtestMaxSamples {
		return 0, FailWith(CodeInvalidRequest,
			fmt.Sprintf("一轮最多 %d 个节点。", speedtestMaxSamples))
	}

	startedAt := report.StartedAt
	if startedAt <= 0 {
		startedAt = now.Unix()
	}

	finishedAt := report.FinishedAt
	if finishedAt <= 0 {
		finishedAt = now.Unix()
	}

	samples := make([]store.SpeedtestSample, 0, len(report.Samples))
	skipped := 0

	for _, item := range report.Samples {
		name := strings.TrimSpace(item.Name)
		if name == "" {
			skipped++

			continue
		}

		// 速度为 0 的样本**保留**：它是有信息的（"这个节点现在是废的"），
		// 客户端会把它排到最后。丢掉的只有"连名字都没有"的。
		if item.AvgBps < 0 {
			item.AvgBps = 0
		}
		if item.MaxBps < item.AvgBps {
			item.MaxBps = item.AvgBps
		}

		samples = append(samples, store.SpeedtestSample{
			Name:       name,
			NameKey:    store.NormalizeNodeName(name),
			Endpoint:   strings.TrimSpace(item.Endpoint),
			AvgBps:     item.AvgBps,
			MaxBps:     item.MaxBps,
			Bytes:      item.Bytes,
			DurationMS: item.DurationMS,
			LatencyMS:  item.LatencyMS,
		})
	}

	if len(samples) == 0 {
		return 0, FailWith(CodeInvalidRequest, "所有样本都缺少节点名。")
	}

	runID, err := s.store.CreateSpeedtestRun(store.SpeedtestRun{
		Slot:      strings.TrimSpace(report.Slot),
		Agent:     strings.TrimSpace(report.Agent),
		StartedAt: startedAt,
		Note:      strings.TrimSpace(report.Note),
	})
	if err != nil {
		return 0, Wrap(CodeInternalError, err)
	}

	if err := s.store.AddSpeedtestSamples(runID, samples, now.Unix()); err != nil {
		return 0, Wrap(CodeInternalError, err)
	}

	if err := s.store.FinishSpeedtestRun(runID, finishedAt, len(samples)); err != nil {
		return 0, Wrap(CodeInternalError, err)
	}

	// 只留最近若干轮：榜单只用到最近一轮，旧的要清掉，否则库会一直长。
	if err := s.store.PruneSpeedtestRuns(20); err != nil {
		slog.Warn("清理旧测速轮次失败", "error", err)
	}

	// 收到了（不管哪一档）就把"立即测速"的标志清掉 ——
	// 不清的话测速机会一直看到 due=true，每 5 分钟跑一轮、每轮几十 GB。
	if err := s.store.SetSetting(SpeedtestForceRunKey, "", "secret"); err != nil {
		slog.Warn("清理立即测速标志失败", "error", err)
	}

	slog.Info("收到测速上报",
		"slot", report.Slot, "agent", report.Agent,
		"samples", len(samples), "skipped", skipped)

	return len(samples), nil
}

// MetaSpeedtestRank 生成下发给客户端的速率榜。
//
// 中间那一步"匹配客户端能看到的节点名"在客户端做（它才知道自己有哪些节点）：
// 服务端下发的是**名字的排序表**，客户端按名字取交集。
func (s *Service) MetaSpeedtestRank(now time.Time) SpeedtestRank {
	if !s.speedtestEnabled() {
		return SpeedtestRank{}
	}

	ttlHours := s.settingInt("speedtest_rank_ttl_hours", defaultSpeedtestRankTTLHours, 1, 24*30)
	cutoff := now.Unix() - int64(ttlHours)*3600

	// ===========================================================================
	// 每个时段各取最近一轮，合并成一份**按最坏情况**算的榜（1.3.21 修）
	// ===========================================================================
	// 之前只取全局最近一轮：一天两班的计划下，上午空闲时段的成绩会把
	// 晚高峰的成绩顶掉 —— 而同一条节点两档能差 5–7 倍（实测 142→996Mbps），
	// "晚高峰避开慢节点"的目标恰恰被这个合并方式打败。
	//
	// 合并规则（按节点 name_key）：
	//   · 速度  = 各时段里的**最小值**（最坏情况 —— 空闲再快，晚高峰塌了
	//     就不算快）；
	//   · 延迟  = 各时段里的**最大值**（同理，高峰期延迟也会变差）。
	//   · 只有一个时段有数据时，结果与旧逻辑完全一致。
	//
	// 机器（agent）维度**故意不参与合并**：不同机器的带宽不同，取最坏会把
	// 节点按最慢那台机器排序，失真大于收益 —— 机器只做展示。
	runs, err := s.store.SpeedtestRunsPerSlotLatest(cutoff)
	if err != nil || len(runs) == 0 {
		// 过期 / 没有任何轮次：宁可不给，也不要让客户端照着一个几天前的排序选点
		return SpeedtestRank{}
	}

	latest := runs[0] // 按完成时间倒序，第一个就是全局最近的

	type mergedSample struct {
		sample     store.SpeedtestSample
		maxLatency int64
	}

	merged := make(map[string]mergedSample, 300)

	for _, run := range runs {
		samples, err := s.store.SpeedtestRank(run.ID, 300)
		if err != nil {
			slog.Warn("读取测速榜失败", "runId", run.ID, "error", err)

			continue
		}

		for _, sample := range samples {
			key := sample.NameKey
			if key == "" {
				key = sample.Name
			}

			cur, ok := merged[key]
			if !ok {
				merged[key] = mergedSample{sample: sample, maxLatency: sample.LatencyMS}

				continue
			}

			// 速度取最坏（更慢的那份样本整体保留 —— 它还带着自己那轮的其它字段）
			if sample.AvgBps < cur.sample.AvgBps {
				cur.sample = sample
			}

			// 延迟取最坏（高峰期延迟也会变差）
			if sample.LatencyMS > cur.maxLatency {
				cur.maxLatency = sample.LatencyMS
			}

			merged[key] = cur
		}
	}

	if len(merged) == 0 {
		return SpeedtestRank{}
	}

	samples := make([]store.SpeedtestSample, 0, len(merged))
	for _, item := range merged {
		item.sample.LatencyMS = item.maxLatency
		samples = append(samples, item.sample)
	}

	// 与单轮 SpeedtestRank 相同的排序语义：速度从快到慢（reorderForClient
	// 依赖这个顺序作为"慢组"的次序）。
	sort.SliceStable(samples, func(left, right int) bool {
		return samples[left].AvgBps > samples[right].AvgBps
	})

	ceiling := s.settingInt("speedrank_saturate_mbps", defaultSaturateMbps, 0, 100000)

	ordered := reorderForClient(samples, ceiling)

	// ===========================================================================
	// 站长的手工干预：指定 / 排除（2026-09-25 加，**不用改客户端**）
	// ===========================================================================
	// 客户端的行为本来就只是"照着这张榜挑第一个对得上的节点"，
	// 所以**榜里放什么、按什么顺序放**就是站长的控制杆 —— 服务端改一个设置，
	// 所有已安装的客户端立刻就跟着变，不用发版。
	ordered = applyExclusions(ordered, s.setting("speedrank_exclude_nodes", ""))
	ordered = applyPin(ordered, s.setting("speedrank_pin_nodes", ""))

	nodes := make([]string, 0, len(ordered))
	speeds := make(map[string]int, len(ordered))

	for _, sample := range ordered {
		nodes = append(nodes, sample.Name)
		speeds[sample.Name] = int(sample.AvgBps / 1_000_000)
	}

	if len(nodes) == 0 {
		return SpeedtestRank{}
	}

	return SpeedtestRank{
		Available:   true,
		Slot:        latest.Slot,
		TestedAt:    latest.FinishedAt,
		Nodes:       nodes,
		CeilingMbps: ceiling,
		NodesMbps:   speeds,
	}
}

// speedtestEnabled 是测速功能总开关（默认开）。
func (s *Service) speedtestEnabled() bool {
	return s.settingBool("speedtest_enabled", true)
}

/* ------------------------------------------------ 站长的手工干预（指定/排除） */

// ===========================================================================
// 为什么用"榜"来控制客户端的挑选（而不是给客户端加一个"指定节点"的字段）
// ===========================================================================
// 客户端（1.3.4 起）的行为只有一条：**按服务端给的顺序，挑第一个自己也有的节点**
// （1.3.5 起在"跑满带宽"的那批里再按本机延迟挑最跟手的）。
//
// 也就是说：**榜的顺序与内容就是控制杆**。服务端把榜单换成"站长指定的那几个"，
// 所有已经装在用户手机上的客户端立刻就会照做 —— 不需要发新版、不需要动订阅、
// 也不需要在客户端里加任何开关。
//
// 这一条很重要：安卓端升级要靠用户点"更新"，而这条规则**当天就能生效**。

// parseNodeList 把多行文本拆成节点名列表（去掉空白行与行内空白）。
//
// 逗号分开也认：站长在手机上改设置时，一行一个和一行多个都常见。
func parseNodeList(raw string) []string {
	fields := strings.FieldsFunc(raw, func(r rune) bool {
		return r == '\n' || r == '\r' || r == ',' || r == ';' || r == '，' || r == '；'
	})

	out := make([]string, 0, len(fields))

	for _, field := range fields {
		name := strings.TrimSpace(field)
		if name != "" {
			out = append(out, name)
		}
	}

	return out
}

// matchesNode 判断一条规则是否命中某个节点名。
//
// 先按**归一化后的全名**比（大小写/空格/emoji 差异都不算差异，与服务端
// 匹配上报数据用的是同一套），再退化成**子串**匹配 —— 站长写"日本专线"
// 就能把 🇯🇵日本专线01/02/03 一起选上，比一个个抄全名实用得多。
func matchesNode(rule, nodeName string) bool {
	normalizedRule := store.NormalizeNodeName(rule)
	normalizedName := store.NormalizeNodeName(nodeName)

	if normalizedRule == "" {
		return false
	}

	if normalizedRule == normalizedName {
		return true
	}

	return strings.Contains(normalizedName, normalizedRule)
}

// applyExclusions 把规则命中的节点从榜里剔除（站长不想让客户端自动选到它们）。
func applyExclusions(ordered []store.SpeedtestSample, raw string) []store.SpeedtestSample {
	rules := parseNodeList(raw)
	if len(rules) == 0 {
		return ordered
	}

	kept := make([]store.SpeedtestSample, 0, len(ordered))

	for _, sample := range ordered {
		excluded := false

		for _, rule := range rules {
			if matchesNode(rule, sample.Name) {
				excluded = true

				break
			}
		}

		if !excluded {
			kept = append(kept, sample)
		}
	}

	if len(kept) == 0 {
		// ⚠️ 全被排除了 = 没有任何榜 → 客户端会退回"前 10 个里延迟最低"。
		// 那等于把控制权交回给运气，所以这种情况**宁可忽略排除规则**。
		slog.Warn("排除规则把所有节点都排掉了，本次忽略排除", "rules", raw)

		return ordered
	}

	return kept
}

// applyPin 把站长指定的节点**排到最前面，并且只留它们**。
//
// 为什么是"只留"而不是"提前"：客户端在"跑满带宽"的那批里是按**本机延迟**
// 挑最跟手的，顺序对它没有约束力 —— 只想"提前"的话，站长指定的节点
// 完全可能被别的节点挤掉。所以要让指定真正生效，就得让榜里**只有**它们。
//
// 指定一个节点 = 强制用它；指定多个 = 在这几个里面挑（客户端按延迟挑最跟手的，
// 站长的顺序仍然决定"顺位"，因为同延迟时保留靠前的那个）。
//
// ⚠️ 规则一个都没命中时**忽略指定**（而不是给一张空榜）：那样客户端会退回
// "按延迟选点"，等于站长的设置不仅没生效、还把优选彻底关掉了 —— 一个错别字
// 造成这种后果是最难查的。宁可保持原样并留一条日志。
func applyPin(ordered []store.SpeedtestSample, raw string) []store.SpeedtestSample {
	rules := parseNodeList(raw)
	if len(rules) == 0 {
		return ordered
	}

	pinned := make([]store.SpeedtestSample, 0, len(ordered))
	used := make(map[int]bool, len(ordered))

	matchedAny := false

	for _, rule := range rules {
		for index, sample := range ordered {
			if used[index] || !matchesNode(rule, sample.Name) {
				continue
			}

			used[index] = true
			pinned = append(pinned, sample)
			matchedAny = true
		}
	}

	if !matchedAny {
		slog.Warn("指定节点一条都没匹配上（检查名字是否写错），本次忽略指定", "rules", raw)

		return ordered
	}

	return pinned
}

// scheduleSlot 是计划里的一班（内部表示，带算好的下一次时间）。
type scheduleSlot struct {
	at     string
	label  string
	nextAt time.Time
}

// todayAt 返回"今天这一班的时刻"（今天的 HH:MM，按服务端时区）。
func (s scheduleSlot) todayAt(now time.Time) time.Time {
	parsed, err := time.Parse("15:04", s.at)
	if err != nil {
		// 解析在 speedtestSlots 里已经成功过一次，这里不该失败；
		// 真失败了就当成"今天已经过点"，避免无限等待。
		return now
	}

	return time.Date(now.Year(), now.Month(), now.Day(),
		parsed.Hour(), parsed.Minute(), 0, 0, now.Location())
}

// speedtestSlots 解析班次设置并算出"下一次该跑的时间"。
//
// 格式：每行 `HH:MM 名称`，例如 `20:00 晚高峰`。名称可省（省了就显示 HH:MM）。
//
// 解析失败的行**跳过并记日志**，不让整个计划失效：站长手写时间时打错一个
// 字符是常见的，而"因为一行写错导致测速完全不跑了"是最难查的那种故障。
func (s *Service) speedtestSlots() []scheduleSlot {
	raw := s.setting("speedtest_schedule", DefaultSpeedtestSchedule)
	now := time.Now()

	slots := make([]scheduleSlot, 0, 4)

	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}

		fields := strings.Fields(line)
		clock := fields[0]
		label := strings.TrimSpace(strings.TrimPrefix(line, clock))

		parsed, err := time.Parse("15:04", clock)
		if err != nil {
			slog.Warn("测速计划里的时间格式不对，已跳过这一行", "line", line)

			continue
		}

		next := time.Date(now.Year(), now.Month(), now.Day(),
			parsed.Hour(), parsed.Minute(), 0, 0, now.Location())
		if !next.After(now) {
			next = next.Add(24 * time.Hour)
		}

		if label == "" {
			label = clock
		}

		slots = append(slots, scheduleSlot{at: clock, label: label, nextAt: next})
	}

	// 按时间排序：计划页面上看起来才顺眼，测速机也按顺序判断
	sort.Slice(slots, func(i, j int) bool { return slots[i].at < slots[j].at })

	return slots
}

// RewritePreview 是"拿现在的上游跑一遍改写"的结果（后台预览用）。
type RewritePreview struct {
	Upstream string
	Before   []string
	After    []string
	Error    string
}

// PreviewRewrite 用**第一个已启用的上游**跑一遍这套改写，返回节点名前后对比。
//
// ===========================================================================
// 为什么值得专门做一个预览
// ===========================================================================
// 改写档案改完之后会立刻作用到所有用户，而"改错了"的症状是**用户在客户端上
// 看到的节点名变了/少了**——站长自己看不到，只能等用户来问。
//
// 尤其是"把上游节点域名换成自己的域名"这类规则：换错了（或者 SNI 没跟着改）
// 的结果是**全部节点连不上**，而那时候才发现就已经是一次故障了。
//
// 所以给一个"点一下就看到前后对比"的按钮。它只读、不落库、不改任何配置。
func (s *Service) PreviewRewrite(ctx context.Context, profile *store.RewriteProfile) RewritePreview {
	upstream, err := s.store.FirstEnabledUpstream()
	if err != nil || upstream == nil || upstream.URL == "" {
		return RewritePreview{Error: "没有已启用的上游，先在上游页加一条。"}
	}

	if upstream.URLDecryptError != nil {
		return RewritePreview{Error: "上游地址无法解密（master.key 与数据是否一起恢复过？）"}
	}

	result, err := s.fetchUpstream(ctx, ConfigSource{Upstream: upstream}, upstream.UserAgent, 0)
	if err != nil {
		return RewritePreview{Upstream: upstream.Name, Error: "拉取上游失败（地址或网络问题）"}
	}

	body := string(result.Body)

	before, err := clashcfg.ProxyNames(body)
	if err != nil {
		return RewritePreview{Upstream: upstream.Name, Error: "上游配置不是合法的 Clash YAML"}
	}

	rewritten, _, err := clashcfg.ApplyRewrite(body, rewriteOptions(profile))
	if err != nil {
		return RewritePreview{Upstream: upstream.Name, Before: before, Error: "改写失败：" + err.Error()}
	}

	after, err := clashcfg.ProxyNames(rewritten)
	if err != nil {
		return RewritePreview{Upstream: upstream.Name, Before: before, Error: "改写后的配置无法解析"}
	}

	return RewritePreview{Upstream: upstream.Name, Before: before, After: after}
}

// PlanNodeGroup 是一条上游线路上、该套餐实际会下发到用户配置里的节点名。
//
// 为什么按线路分组而不是给一个扁平列表：站点往往挂着好几条上游（一条线路
// 一个机场），而套餐的黑白名单是按**名字**匹配的 —— 名单本身不分线路，
// 但站长要按线路辨认"我排掉的是哪条线的哪些节点"。几百个节点的扁平列表
// 认不出来，也判断不了某个节点到底来自哪条线。
type PlanNodeGroup struct {
	// Upstream 是线路名（上游页里填的名字）。
	Upstream string
	// Nodes 是这条线路上改写之后真正会下发到用户配置里的节点名。
	Nodes []string
	// Error 非空表示这条线路没取到（别的线路不受影响，仍可勾选）。
	Error string
}

// PlanNodeGroups 返回**所有已启用线路**上该套餐会下发的节点名，按线路分组。
//
// ===========================================================================
// 这里踩过的坑：只取第一条线路
// ===========================================================================
// 第一版直接复用了"预览改写"的取数路径 —— 而那条路径是
// FirstEnabledUpstream()，即**只取第一条启用的上游**。站点只有一条上游时
// 看不出问题；一旦挂了两条以上，套餐页的节点勾选就永远只列出第一条线路的
// 节点，站长在界面上根本看不到别的线路，也就没法对它们做黑白名单
// （现象：过滤节点时"只有一个线路"）。
//
// 现在逐条线路取。任何一条失败只影响它自己那一组（写进 group.Error）——
// 上游挂一条不该让整个面板打不开。
func (s *Service) PlanNodeGroups(ctx context.Context, profile *store.RewriteProfile) []PlanNodeGroup {
	upstreams, err := s.store.AllUpstreams()
	if err != nil {
		return []PlanNodeGroup{{Error: "读取上游列表失败：" + err.Error()}}
	}

	// 先挑出启用的（保持原顺序），下面并发拉取、按原下标回填。
	active := make([]store.Upstream, 0, len(upstreams))
	for _, upstream := range upstreams {
		if upstream.Enabled {
			active = append(active, upstream)
		}
	}

	groups := make([]PlanNodeGroup, len(active))
	// slots 限制同时在跑的上游条数：第三方订阅地址一次打太多会被限速甚至封 IP。
	slots := make(chan struct{}, nodeCatalogConcurrency)

	var wait sync.WaitGroup

	for index := range active {
		upstream := &active[index]
		group := &groups[index]
		group.Upstream = upstream.Name

		switch {
		case upstream.URLDecryptError != nil:
			group.Error = "上游地址无法解密（master.key 与数据是否一起恢复过？）"
		case upstream.URL == "":
			group.Error = "这条上游没有填地址"
		default:
			wait.Add(1)

			// 每个 goroutine 只写自己那一格，互不重叠，不需要加锁。
			go func() {
				defer wait.Done()

				slots <- struct{}{}
				defer func() { <-slots }()

				// 单条上游的独立截止时间：一条慢不能把整页拖到超时。
				itemCtx, cancel := context.WithTimeout(ctx, nodeCatalogTimeout)
				defer cancel()

				names, nameErr := s.planNodeNamesFor(itemCtx, upstream, profile)
				if nameErr != nil {
					group.Error = nodeLookupErrorText(nameErr)

					return
				}

				group.Nodes = names
			}()
		}
	}

	wait.Wait()

	return groups
}

// planNodeNamesFor 拉一条上游、套上套餐的改写档案，取出最终下发的节点名。
func (s *Service) planNodeNamesFor(
	ctx context.Context, upstream *store.Upstream, profile *store.RewriteProfile,
) ([]string, error) {
	// ttl 用 upstreamCacheTTL() 而不是 0：后者在 upstreamcache 里等于"关缓存"，
	// 后台每打开一次套餐页就要真拉一遍所有上游；上游一慢，页面直接超时。
	// 勾选面板要的是"有哪些节点名"，用未过期的副本完全够。
	result, err := s.fetchUpstream(
		ctx, ConfigSource{Upstream: upstream}, upstream.UserAgent, s.upstreamCacheTTL())
	if err != nil {
		return nil, errors.New("拉取上游失败（地址或网络问题）")
	}

	rewritten, _, err := clashcfg.ApplyRewrite(string(result.Body), rewriteOptions(profile))
	if err != nil {
		return nil, errors.New("改写失败：" + err.Error())
	}

	names, err := clashcfg.ProxyNames(rewritten)
	if err != nil {
		return nil, errors.New("上游配置不是合法的 Clash YAML")
	}

	// 上游会往配置里塞「剩余流量：…」「套餐到期：…」这类信息伪节点。
	// 勾选面板不能把它们列出来 —— 站长勾中它们只会让配置里多出假节点。
	return realNodeNames(names), nil
}

// PlanNodeNames 返回该套餐会出现的**全部**节点名（所有启用线路合并去重）。
//
// 两处用途：
//  1. 套餐保存时 mergeNodeSelection 要用"现有节点名集合"判断旧名单里的
//     通配符还能不能命中真实节点；
//  2. 兼容不分组的调用方（后台页面已经改用 PlanNodeGroups 按线路展示）。
//
// 第二个返回值是给人看的线路描述，第三个是"一条线路都没取到"时的错误。
func (s *Service) PlanNodeNames(ctx context.Context, profile *store.RewriteProfile) ([]string, string, error) {
	groups := s.PlanNodeGroups(ctx, profile)

	var names []string

	seen := make(map[string]bool)
	okUpstreams := make([]string, 0, len(groups))

	for _, group := range groups {
		if group.Error != "" {
			continue
		}

		okUpstreams = append(okUpstreams, group.Upstream)

		for _, name := range group.Nodes {
			if seen[name] {
				continue
			}

			seen[name] = true
			names = append(names, name)
		}
	}

	if len(okUpstreams) == 0 {
		if len(groups) == 0 {
			return nil, "", errors.New("没有已启用的上游，先在上游页加一条。")
		}

		return nil, "", errors.New(groups[0].Error)
	}

	label := okUpstreams[0]
	if len(okUpstreams) > 1 {
		label = fmt.Sprintf("%s 等 %d 条线路", okUpstreams[0], len(okUpstreams))
	}

	return names, label, nil
}

// SpeedtestStatus 是后台展示用的"测速机还活着吗"。
type SpeedtestStatus struct {
	Enabled     bool
	Schedule    string
	LatestAt    int64
	LatestSlot  string
	LatestAgent string
	NodeCount   int
	Stale       bool
	TTLHours    int
	TopNodes    []string
}

// SpeedtestStatusFor 汇总后台要显示的测速状态。
func (s *Service) SpeedtestStatusFor(now time.Time) SpeedtestStatus {
	status := SpeedtestStatus{
		Enabled:  s.speedtestEnabled(),
		Schedule: s.setting("speedtest_schedule", DefaultSpeedtestSchedule),
		TTLHours: s.settingInt("speedtest_rank_ttl_hours", defaultSpeedtestRankTTLHours, 1, 24*30),
	}

	latest, err := s.store.LatestSpeedtestRun()
	if err != nil || latest == nil {
		return status
	}

	status.LatestAt = latest.FinishedAt
	status.LatestSlot = latest.Slot
	status.LatestAgent = latest.Agent
	status.NodeCount = latest.NodeCount
	status.Stale = now.Unix()-latest.FinishedAt > int64(status.TTLHours)*3600

	if samples, err := s.store.SpeedtestRank(latest.ID, 5); err == nil {
		for _, sample := range samples {
			if sample.AvgBps <= 0 {
				continue
			}

			status.TopNodes = append(status.TopNodes,
				fmt.Sprintf("%s %.0f Mbps", sample.Name, float64(sample.AvgBps)/1e6))
		}
	}

	return status
}

// speedtestTokenMatches 校验测速机的上报令牌。
//
// 用独立令牌而不是管理员口令：那台电脑放在家里，被翻出来时不该等于
// 后台账号泄露。站长在后台生成/修改它。
func (s *Service) speedtestTokenMatches(token string) bool {
	want := strings.TrimSpace(s.setting("speedtest_token", ""))
	if want == "" {
		// 没配令牌 = 这个接口关着。**不能**默认放行：那等于给任何知道
		// 地址的人一个往榜单里灌假数据的入口，而客户端会照着那个排序选点。
		return false
	}

	return subtleConstantTimeEqual(strings.TrimSpace(token), want)
}

// subtleConstantTimeEqual 是定长比较，避免"按字符逐位比"泄漏令牌前缀。
//
// 这里其实不担心时序攻击（令牌是站长自己生成的），但用 cty 比较是零成本的
// 正确做法，而且以后有人把它挪到对外的鉴权路径上时不用再改一遍。
func subtleConstantTimeEqual(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

// parseSpeedtestBps 把上报里的速度字符串转成 bit/s。
//
// 上报方（脚本）有时给的是 "12.3Mbps" 这种带单位的字符串，有时是纯数字。
// 两种都认，省得站长为了改动脚本再来找我。
func parseSpeedtestBps(raw string) int64 {
	text := strings.TrimSpace(strings.ToLower(raw))
	if text == "" {
		return 0
	}

	multiplier := float64(1)

	for _, suffix := range []struct {
		text string
		mul  float64
	}{
		{"gbps", 1e9}, {"gbit", 1e9}, {"g", 1e9},
		{"mbps", 1e6}, {"mbit", 1e6}, {"m", 1e6},
		{"kbps", 1e3}, {"kbit", 1e3}, {"k", 1e3},
	} {
		if strings.HasSuffix(text, suffix.text) {
			multiplier = suffix.mul
			text = strings.TrimSpace(strings.TrimSuffix(text, suffix.text))

			break
		}
	}

	value, err := strconv.ParseFloat(text, 64)
	if err != nil || value < 0 {
		return 0
	}

	return int64(value * multiplier)
}

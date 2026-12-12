package cncp

import (
	"log/slog"
	"time"
)

// ===========================================================================
// 在线时长：心跳累加
// ===========================================================================
//
// ===========================================================================
// 这套埋点衡量的到底是什么（别把它理解成"VPN 常驻时长"）
// ===========================================================================
// **客户端在用的时长**：客户端连着节点、并且它自己在运行（安卓前台、
// Windows 开着窗口或缩在托盘）时，每约 60 秒上报一次心跳。
//
// 所以：
//
//	· 安卓退到后台 → 心跳停 → 不计入（这更接近"用户实际用了多久"）
//	· 客户端被杀 / 手机重启 → 心跳停 → 不计入（天然的"结束"，不需要配对）
//	· 笔记本合盖睡眠 8 小时 → 醒来第一拍心跳的间隔会很大，被上限截掉
//	  （见 heartbeatMaxGapSeconds），不会把睡眠算成在线
//
// 后台的文案也按这个口径写（「在线时长」下面标注了它是"客户端在用时"），
// 免得站长把它当成"流量跑了多久"——那是两件事。
const (
	// heartbeatMaxGapSeconds 是单次心跳最多能折算多少秒。
	//
	// 客户端每 60 秒报一次，正常间隔就是 60。上限取 180 秒：
	// 允许丢两拍（弱网、系统调度），而"睡了一觉"这种大间隔会被截成 180 秒 ——
	// 不截的话，一台电脑合盖一夜再打开，会往当天记出 8 小时"在线"。
	heartbeatMaxGapSeconds = 180
)

// HeartbeatResult 是心跳的响应（客户端目前不用它，但返回给调用方便于排障）。
type HeartbeatResult struct {
	// AddedSeconds 是这次心跳为"今天"贡献了多少秒（0 = 第一拍或间隔异常）。
	AddedSeconds int64 `json:"addedSeconds"`
	// TodaySeconds 是该账号今天的累计在线秒数。
	TodaySeconds int64 `json:"todaySeconds"`
	// AddedBytes 是这次心跳为"今天"计入的用量（客户端上报的累计值之差）。
	//
	// 只在客户端**带上了用量上报**时才有值 —— 老客户端不带这个字段，
	// 于是它永远是 0（那些客户端只能提供在线时长，见下面的说明）。
	AddedBytes int64 `json:"addedBytes"`
	// TodayBytes 是该账号今天累计的用量（客户端上报口径）。
	TodayBytes int64 `json:"todayBytes"`
	ServerTime int64 `json:"serverTime"`
}

// HeartbeatInput 是心跳带来的数据。
//
// 为什么把"用量"和"心跳"放在同一个接口：两者都是"客户端正在用"这件事的证据，
// 而且由客户端的同一个定时器发出（见客户端里的 HeartbeatPolicy / 心跳策略）。
// 分成两个接口只会让两边的计时器各跑各的，然后慢慢错开。
type HeartbeatInput struct {
	// UsedBytes 是客户端内核的**代理流量累计值**（up + down，从内核启动起）。
	//
	// ⚠️ 必须是"累计值"，不能是"这次用了多少"：增量的计算放在服务端
	// （见 store.RecordClientTraffic）。0 或不传 = 这个客户端还不支持上报。
	UsedBytes int64

	// ClientVersion 是客户端版本（1.3.26 起新客户端的心跳会带上）。
	// 空串 = 老客户端没带 —— 设备上保留注册时的 appVersion 不动。
	ClientVersion string
}

// RecordHeartbeat 记一次"我还连着"的心跳。
//
// ===========================================================================
// 为什么用"距上次心跳的间隔"而不是"客户端报时长"
// ===========================================================================
// 让客户端自己算并上报"我刚才在线了 60 秒"是不可信的：客户端时钟会漂、
// 会被用户改、重装之后内存里的计数器也没了。而"服务端用两次心跳的到达时间
// 相减"只依赖服务端时钟，客户端怎么报都影响不了结果 —— 它最多只能
// **少报**（不发心跳就不计时），而那正是我们想要的语义。
func (s *Service) RecordHeartbeat(session *Session, ip string) (HeartbeatResult, error) {
	return s.RecordHeartbeatWith(session, ip, HeartbeatInput{})
}

// RecordHeartbeatWith 与 RecordHeartbeat 相同，额外带上客户端上报的用量。
//
// 用量上报是本版（服务端 2.20.0 / 客户端 1.3.1）新增的：上游只报整条线路的
// 累计用量，所以"某个账号用了多少"只能由客户端的内核数出来再报上来。
// 老客户端不传 UsedBytes，这条路径照常工作（只是没有账号级用量）。
func (s *Service) RecordHeartbeatWith(
	session *Session,
	ip string,
	input HeartbeatInput,
) (HeartbeatResult, error) {
	if session == nil || session.Account == nil {
		return HeartbeatResult{}, Fail(CodeUnauthorized)
	}

	accountID := session.Account.AccountID

	// 会话一定绑定在一台设备上（登录时就校验过），但字段是可空指针，
	// 所以这里判一下而不是直接解引用 —— 空设备 ID 会让心跳游标变成全局共享的，
	// 那会把多个账号/设备的时间混在一起。
	deviceID := ""
	if session.Device != nil {
		deviceID = session.Device.DeviceID
	}
	if deviceID == "" {
		return HeartbeatResult{}, FailWith(CodeDeviceNotActive, "Device information missing. Please sign in again.")
	}

	now := time.Now()
	unixNow := now.Unix()

	// 服务器本地日期：与 usage_daily / RegistrationSeries 保持一致
	//（三者必须同一天口径，否则趋势图上"某天"对不上）。
	day := now.Format("2006-01-02")

	lastAt, found, err := s.store.ConnectionCursorFor(deviceID)
	if err != nil {
		// 读游标失败不该拦住心跳：最坏结果是这一拍不计时（下一次心跳会补上
		// 间隔），而不是让用户的在线时长统计整个失效。
		slog.Warn("stats: failed to read the heartbeat cursor", "deviceId", deviceID, "error", err)

		found = false
	}

	added := int64(0)

	if found && unixNow > lastAt {
		added = unixNow - lastAt
		if added > heartbeatMaxGapSeconds {
			added = heartbeatMaxGapSeconds
		}
	}

	// 先更新游标再累加：顺序反了的话，累加失败会导致下一拍把同一段时间
	// 再算一次（重复计入）；而游标先走一步最多是漏记这一段。
	if err := s.store.TouchConnectionCursor(deviceID, accountID, unixNow); err != nil {
		slog.Warn("stats: failed to update the heartbeat cursor", "deviceId", deviceID, "error", err)
	}

	// 在线标记 + 版本记录（「在线用户」页的数据源）：
	// 心跳是在线的唯一可靠信号（连接期间每 60 秒一拍），顺带把设备
	// last_seen 与客户端版本刷成最新的。
	if err := s.store.TouchDevice(deviceID, ip, unixNow); err != nil {
		slog.Warn("stats: failed to update device last-seen", "deviceId", deviceID, "error", err)
	}

	if input.ClientVersion != "" {
		if err := s.store.SetDeviceVersion(deviceID, input.ClientVersion); err != nil {
			slog.Warn("stats: failed to record client version", "deviceId", deviceID, "error", err)
		}
	}

	if added > 0 {
		if err := s.store.AddConnectionSeconds(accountID, deviceID, day, added, now.Unix()); err != nil {
			slog.Warn("stats: failed to accumulate online seconds", "account", accountID, "error", err)

			added = 0
		}
	}

	today, err := s.store.ConnectionSecondsFor(accountID, day)
	if err != nil {
		// 只是回显用的数字，取不到就算了（客户端也不依赖它）。
		slog.Debug("stats: failed to read today's online seconds", "account", accountID, "error", err)
	}

	if added > 0 {
		slog.Debug("stats: online seconds added",
			"account", accountID, "deviceId", deviceID, "added", added, "ip", ip)
	}

	// ---- 账号用量（客户端上报的累计值之差）----
	//
	// 失败只记日志：统计是旁路，不能因为它出错就让在线时长也丢。
	addedBytes := int64(0)

	if input.UsedBytes > 0 {
		delta, err := s.store.RecordClientTraffic(deviceID, accountID, input.UsedBytes, day, unixNow)
		if err != nil {
			slog.Warn("stats: failed to record client usage", "account", accountID, "error", err)
		} else {
			addedBytes = delta

			if delta > 0 {
				slog.Debug("stats: account bytes added",
					"account", accountID, "deviceId", deviceID, "added", delta)

				// ---- 额度判定用的"个人已用量" ----
				//
				// account_traffic_daily 记的是"这个账号这一天用了多少"（统计用），
				// 而额度判定读的是 account_plans.last_used_bytes（这一条套餐用了
				// 多少）。两处都必须由**客户端上报**驱动：上游只报整条线路的
				// 共享累计，拿它当个人用量会把别人的流量算到用户头上。
				if err := s.store.AddGrantUsage(accountID, delta, unixNow); err != nil {
					slog.Warn("stats: failed to accumulate plan usage", "account", accountID, "error", err)
				}

			}
		}
	}

	todayBytes, err := s.store.AccountTrafficFor(accountID, day)
	if err != nil {
		slog.Debug("stats: failed to read today's account usage", "account", accountID, "error", err)
	}

	return HeartbeatResult{
		AddedSeconds: added,
		TodaySeconds: today,
		AddedBytes:   addedBytes,
		TodayBytes:   todayBytes,
		ServerTime:   unixNow,
	}, nil
}

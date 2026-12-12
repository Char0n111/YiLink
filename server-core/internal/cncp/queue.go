package cncp

import (
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ===========================================================================
// 在线人数上限与排队
// ===========================================================================
// 站长的需求：设一个最高在线连接数，满了之后后面的人排队。
//
// 几条设计决定（都不是随手选的）：
//
// 1. 默认关闭（设置留空或 0 表示不限）。这个开关配错的代价是所有新用户连不上，
//    所以必须由站长显式打开，绝不能有默认上限。
//
// 2. 按设备算（站长 2026-10-14 明确）。与后台「在线」页同一个口径：
//    最近 onlineWindow 内有过心跳的设备数。
//
// 3. 已经在线的设备永远放行。它本来就在名额里，重连、换节点、刷新配置不该
//    把自己卡进队伍。少了这条，用户一重连就会排到自己后面去。
//
// 4. 先到先得，不需要常驻任务：每次有人来取配置时现算 —— 有空位就放行并把
//    他从队里摘掉，没空位就给他一个位置。用定时器去推队列会引入
//    「谁先被叫到」的不确定性，而那种不确定性没法向用户解释。
//
// 5. 队列在内存里。它是一条等待线，不是数据：服务重启后大家重排一次即可
//    （等待以秒计），落 SQLite 只会多一份要维护的 schema。
//
// 6. 统计不出来时放行：查询失败宁可超员，也不要把人堵在门外。与这个项目
//    一贯的取舍一致（宁可漏判，不要误伤）。

// onlineWindow 是「在线」的判定窗口。
//
// 与后台「在线」页用同一个值：客户端心跳间隔是 60 秒，5 分钟相当于容忍连丢几拍。
const onlineWindow = 5 * time.Minute

// maxOnlineConnectionsSetting 是站长配置的在线人数上限（0 表示不限）。
const maxOnlineConnectionsSetting = "max_online_connections"

// MaxOnlineConnections 返回在线人数上限；没配或配坏时返回 0（不限）。
func (s *Service) MaxOnlineConnections() int {
	raw := strings.TrimSpace(s.setting(maxOnlineConnectionsSetting, ""))
	if raw == "" {
		return 0
	}

	value, err := strconv.Atoi(raw)
	if err != nil || value < 0 {
		slog.Warn("invalid max_online_connections number; treating as unlimited", "value", raw)

		return 0
	}

	return value
}

// connectionQueue 是一条等着进去的先进先出队列（按设备）。
type connectionQueue struct {
	mu       sync.Mutex
	order    []string
	queuedAt map[string]time.Time
}

func newConnectionQueue() *connectionQueue {
	return &connectionQueue{queuedAt: make(map[string]time.Time)}
}

// enqueue 把设备放进队尾；已经在队里的保持原位。
//
// 不刷新位置是关键：客户端每隔几十秒重试一次，若每次都排到队尾，
// 他就永远轮不到了。
func (q *connectionQueue) enqueue(deviceID string) int {
	q.mu.Lock()
	defer q.mu.Unlock()

	if _, ok := q.queuedAt[deviceID]; !ok {
		q.order = append(q.order, deviceID)
		q.queuedAt[deviceID] = time.Now()
	}

	return q.positionLocked(deviceID)
}

// leave 把设备从队里摘掉（他被放行了，或他根本没在排）。
func (q *connectionQueue) leave(deviceID string) {
	q.mu.Lock()
	defer q.mu.Unlock()

	if _, ok := q.queuedAt[deviceID]; !ok {
		return
	}

	delete(q.queuedAt, deviceID)

	for index, id := range q.order {
		if id == deviceID {
			q.order = append(q.order[:index], q.order[index+1:]...)

			break
		}
	}
}

func (q *connectionQueue) positionLocked(deviceID string) int {
	for index, id := range q.order {
		if id == deviceID {
			return index + 1
		}
	}

	return 0
}

// size 返回当前排队人数（后台与 meta 要显示它）。
func (q *connectionQueue) size() int {
	q.mu.Lock()
	defer q.mu.Unlock()

	return len(q.order)
}

// AdmitToOnline 判定这台设备现在能不能取配置。
//
// 返回 nil 表示放行；返回错误表示要排队（错误里带着排位、队伍长度、当前在线数）。
func (s *Service) AdmitToOnline(session *Session, now time.Time) *APIError {
	limit := s.MaxOnlineConnections()
	if limit <= 0 || session == nil || session.Device == nil {
		// 没配上限：什么都不做（连队列都不必维护）。
		return nil
	}

	deviceID := session.Device.DeviceID

	users, err := s.store.OnlineUsers(now.Add(-onlineWindow).Unix(), now.Format("2006-01-02"))
	if err != nil {
		slog.Warn("online-count tracking failed; allowing this request", "error", err)

		return nil
	}

	// 已经在线的设备（含正在重新取配置的）永远放行。
	for _, user := range users {
		if user.DeviceID == deviceID {
			s.connectQueue.leave(deviceID)

			return nil
		}
	}

	online := len(users)
	if online < limit {
		s.connectQueue.leave(deviceID)

		return nil
	}

	position := s.connectQueue.enqueue(deviceID)
	waiting := s.connectQueue.size()

	slog.Info("online capacity full; device queued",
		"device", deviceID, "account", session.Account.AccountID,
		"online", online, "limit", limit, "position", position, "waiting", waiting)

	return &APIError{
		Code: CodeQueueFull,
		// 文案必须能被**老客户端**直接显示：它们不认识这个错误码，
		// 只会把服务端返回的这句话弹给用户看，所以它得自己说清楚。
		Message: fmt.Sprintf(
			"当前在线已满（%d/%d），你排在第 %d 位（共 %d 台设备在等），请稍后重试。",
			online, limit, position, waiting),
		Extra: map[string]any{
			"queuePosition":     position,
			"queueSize":         waiting,
			"online":            online,
			"limit":             limit,
			"retryAfterSeconds": 30,
		},
	}
}

// OnlineLimitSnapshot 给后台与 meta 用的只读快照。
func (s *Service) OnlineLimitSnapshot(now time.Time) (online, limit, queued int) {
	limit = s.MaxOnlineConnections()
	queued = s.connectQueue.size()

	if users, err := s.store.OnlineUsers(now.Add(-onlineWindow).Unix(), now.Format("2006-01-02")); err == nil {
		online = len(users)
	}

	return online, limit, queued
}

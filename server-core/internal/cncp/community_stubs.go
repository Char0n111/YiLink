package cncp

import (
	"strings"
	"time"
)

// 社区版不含测速上报：测速端点与它的令牌机制属于运营能力，不随社区版开源。
// 这里只保留 meta 的 speedRank 字段形状（老客户端会读它），恒为不可用，
// 客户端按约定退回按延迟选点。

// SpeedtestRank 是 meta.speedRank 的形状。
type SpeedtestRank struct {
	// Available 为 false 时客户端应当完全忽略这个字段（退回按延迟选点）。
	Available    bool           `json:"available"`
	Slot         string         `json:"slot"`
	TestedAt     int64          `json:"testedAt"`
	Nodes        []string       `json:"nodes"`
	CeilingMbps  int            `json:"ceilingMbps,omitempty"`
	NodesMbps    map[string]int `json:"nodesMbps,omitempty"`
}

// MetaSpeedtestRank 社区版恒返回不可用。
func (s *Service) MetaSpeedtestRank(now time.Time) SpeedtestRank {
	return SpeedtestRank{}
}

// parseNodeList 把「一行一个 / 逗号分隔」的节点名单拆成切片。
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

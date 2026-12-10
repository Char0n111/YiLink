package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// ===========================================================================
// 节点筛选模板
// ===========================================================================
// 为什么要有这个东西（而不是复用 plans.allowed_nodes）
// ===========================================================================
// plans.allowed_nodes 是一份**扁平**的名单：这个套餐只出现这些节点。
// 但站长的真实需求是按线路分别筛：
//
//	上游 A（香港中转）  → 只留 "香港" 和 "HK" 开头的节点
//	上游 B（日本直连）  → 只留 "日本" 开头的节点
//
// 一份名单表达不了"哪个上游用哪份"。于是做成模板 + 规则两层：
// 模板挂在套餐上（plans.node_filter_id），规则按 upstream_id 分开存。
//
// ===========================================================================
// 匹配语义：专属规则**覆盖**通用规则，不是叠加
// ===========================================================================
// 一个模板里可能同时有 upstream_id=7 的规则和 upstream_id=0（通用）的规则。
// 在某条 7 号上游上生成配置时，只套 7 号那一条，**不**再套通用的。
//
// 反过来（叠加）的后果很具体：站长给 7 号上游配了"只留香港"的白名单，
// 而通用规则里有一条"移除所有含 test 的节点"黑名单 —— 叠加的话白名单
// 与黑名单同时作用，站长会发现节点比他勾的少，却找不出原因（他只看了
// 7 号那一条规则）。覆盖语义保证"看到哪条就是哪条"。
const (
	NodeFilterAllow = "allow" // 白名单：只保留列出的节点
	NodeFilterBlock = "block" // 黑名单：移除列出的节点

	// NodeFilterAllUpstreams 通配的 upstream_id。
	NodeFilterAllUpstreams int64 = 0
)

// NodeFilter 一份节点筛选模板。
type NodeFilter struct {
	ID      int64
	Name    string
	Note    string
	Enabled bool

	// 列表页显示用的统计，不参与写入。
	RuleCount int
	PlanCount int

	CreatedAt int64
	UpdatedAt int64
}

// NodeFilterRule 模板里的一条规则：针对某个上游的一组节点名。
type NodeFilterRule struct {
	ID         int64
	FilterID   int64
	UpstreamID int64    // NodeFilterAllUpstreams = 对所有上游生效
	Mode       string   // NodeFilterAllow / NodeFilterBlock
	Nodes      []string // 节点名，支持 * 通配符
	SortOrder  int64
}

// NodeFilterMatcher 生成配置时用的匹配结果。
//
// 只带"当前这条上游要用哪两份名单"，因为生成管线只关心这个。
type NodeFilterMatcher struct {
	FilterID   int64
	FilterName string

	// Allow 非空 = 只保留这些节点。
	Allow []string
	// Block = 移除这些节点。
	Block []string
}

// Empty 表示没有任何要套的规则。停用的模板、没有规则的模板都是这个状态。
func (m NodeFilterMatcher) Empty() bool {
	return len(m.Allow) == 0 && len(m.Block) == 0
}

// ===========================================================================
// 读
// ===========================================================================

// ListNodeFilters 列出全部模板（含规则数与被套餐引用数）。
func (s *Store) ListNodeFilters() ([]NodeFilter, error) {
	rows, err := s.db.Query(`
		SELECT f.id, f.name, f.note, f.enabled, f.created_at, f.updated_at,
		       (SELECT COUNT(*) FROM node_filter_rules r WHERE r.filter_id = f.id),
		       (SELECT COUNT(*) FROM plans p WHERE p.node_filter_id = f.id)
		FROM node_filters f
		ORDER BY f.id ASC`)
	if err != nil {
		return nil, fmt.Errorf("store: 读取筛选模板失败：%w", err)
	}
	defer rows.Close()

	var out []NodeFilter
	for rows.Next() {
		var (
			item    NodeFilter
			enabled int
		)
		if err := rows.Scan(&item.ID, &item.Name, &item.Note, &enabled,
			&item.CreatedAt, &item.UpdatedAt, &item.RuleCount, &item.PlanCount); err != nil {
			return nil, fmt.Errorf("store: 读取筛选模板失败：%w", err)
		}
		item.Enabled = enabled != 0
		out = append(out, item)
	}

	return out, rows.Err()
}

// NodeFilterByID 读一份模板。找不到返回 ErrNotFound。
func (s *Store) NodeFilterByID(id int64) (NodeFilter, error) {
	var (
		item    NodeFilter
		enabled int
	)
	err := s.db.QueryRow(`
		SELECT f.id, f.name, f.note, f.enabled, f.created_at, f.updated_at,
		       (SELECT COUNT(*) FROM node_filter_rules r WHERE r.filter_id = f.id),
		       (SELECT COUNT(*) FROM plans p WHERE p.node_filter_id = f.id)
		FROM node_filters f WHERE f.id = ?`, id).
		Scan(&item.ID, &item.Name, &item.Note, &enabled,
			&item.CreatedAt, &item.UpdatedAt, &item.RuleCount, &item.PlanCount)
	if errors.Is(err, sql.ErrNoRows) {
		return NodeFilter{}, ErrNotFound
	}
	if err != nil {
		return NodeFilter{}, fmt.Errorf("store: 读取筛选模板失败：%w", err)
	}

	item.Enabled = enabled != 0

	return item, nil
}

// NodeFilterRules 读一份模板的全部规则。
func (s *Store) NodeFilterRules(filterID int64) ([]NodeFilterRule, error) {
	rows, err := s.db.Query(`
		SELECT id, filter_id, upstream_id, mode, nodes, sort_order
		FROM node_filter_rules
		WHERE filter_id = ?
		ORDER BY upstream_id ASC, sort_order ASC, id ASC`, filterID)
	if err != nil {
		return nil, fmt.Errorf("store: 读取筛选规则失败：%w", err)
	}
	defer rows.Close()

	var out []NodeFilterRule
	for rows.Next() {
		var (
			rule  NodeFilterRule
			nodes string
		)
		if err := rows.Scan(&rule.ID, &rule.FilterID, &rule.UpstreamID,
			&rule.Mode, &nodes, &rule.SortOrder); err != nil {
			return nil, fmt.Errorf("store: 读取筛选规则失败：%w", err)
		}
		rule.Nodes = decodeNodeNames(nodes)
		out = append(out, rule)
	}

	return out, rows.Err()
}

// NodeFilterFor 取「这条上游该用哪份名单」。
//
// upstreamID 传 0 表示"不知道是哪条上游"（例如上游已被删除、套餐还没绑上游），
// 这时只用通用规则 —— 拿专属规则去套一条不相干的线路会误删节点。
func (s *Store) NodeFilterFor(filterID, upstreamID int64) (NodeFilterMatcher, error) {
	if filterID <= 0 {
		return NodeFilterMatcher{}, nil
	}

	filter, err := s.NodeFilterByID(filterID)
	if err != nil {
		return NodeFilterMatcher{}, err
	}

	matcher := NodeFilterMatcher{FilterID: filter.ID, FilterName: filter.Name}

	// 停用的模板：名字带出去（日志里能看出"挂了但没生效"），规则一条不套。
	if !filter.Enabled {
		return matcher, nil
	}

	rules, err := s.NodeFilterRules(filterID)
	if err != nil {
		return NodeFilterMatcher{}, err
	}

	var specific, generic []NodeFilterRule
	for _, rule := range rules {
		switch {
		case upstreamID > 0 && rule.UpstreamID == upstreamID:
			specific = append(specific, rule)
		case rule.UpstreamID == NodeFilterAllUpstreams:
			generic = append(generic, rule)
		}
	}

	// 专属规则覆盖通用规则（见文件头「匹配语义」）。
	chosen := generic
	if len(specific) > 0 {
		chosen = specific
	}

	for _, rule := range chosen {
		switch rule.Mode {
		case NodeFilterAllow:
			matcher.Allow = append(matcher.Allow, rule.Nodes...)
		default:
			matcher.Block = append(matcher.Block, rule.Nodes...)
		}
	}

	matcher.Allow = dedupeNodeNames(matcher.Allow)
	matcher.Block = dedupeNodeNames(matcher.Block)

	return matcher, nil
}

// NodeFilterUsage 统计有多少套餐引用这份模板。删之前必须查。
func (s *Store) NodeFilterUsage(filterID int64) (int, error) {
	var count int
	if err := s.db.QueryRow(
		`SELECT COUNT(*) FROM plans WHERE node_filter_id = ?`, filterID,
	).Scan(&count); err != nil {
		return 0, fmt.Errorf("store: 统计筛选模板引用失败：%w", err)
	}

	return count, nil
}

// ===========================================================================
// 写
// ===========================================================================

// SaveNodeFilter 新建或更新一份模板（含它的全部规则）。
//
// 规则用"全删全插"而不是逐条 diff：规则的数量是几条到几十条，
// diff 的代码量与出错面远大于全量重写；而全删全插在一个事务里，
// 中途失败会整体回滚，不会留下半份模板。
func (s *Store) SaveNodeFilter(filter NodeFilter, rules []NodeFilterRule) (NodeFilter, error) {
	name := strings.TrimSpace(filter.Name)
	if name == "" {
		return NodeFilter{}, errors.New("store: 筛选模板名称不能为空")
	}

	now := time.Now().Unix()

	tx, err := s.db.Begin()
	if err != nil {
		return NodeFilter{}, fmt.Errorf("store: 保存筛选模板失败：%w", err)
	}
	defer func() { _ = tx.Rollback() }()

	enabled := 0
	if filter.Enabled {
		enabled = 1
	}

	if filter.ID == 0 {
		result, err := tx.Exec(`
			INSERT INTO node_filters (name, note, enabled, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?)`,
			name, strings.TrimSpace(filter.Note), enabled, now, now)
		if err != nil {
			return NodeFilter{}, duplicateNameError(err, "筛选模板", name)
		}
		id, err := result.LastInsertId()
		if err != nil {
			return NodeFilter{}, fmt.Errorf("store: 保存筛选模板失败：%w", err)
		}
		filter.ID = id
	} else {
		result, err := tx.Exec(`
			UPDATE node_filters SET name = ?, note = ?, enabled = ?, updated_at = ?
			WHERE id = ?`,
			name, strings.TrimSpace(filter.Note), enabled, now, filter.ID)
		if err != nil {
			return NodeFilter{}, duplicateNameError(err, "筛选模板", name)
		}
		if affected, err := result.RowsAffected(); err == nil && affected == 0 {
			return NodeFilter{}, ErrNotFound
		}
	}

	if _, err := tx.Exec(`DELETE FROM node_filter_rules WHERE filter_id = ?`, filter.ID); err != nil {
		return NodeFilter{}, fmt.Errorf("store: 保存筛选规则失败：%w", err)
	}

	for index, rule := range rules {
		mode := rule.Mode
		if mode != NodeFilterAllow {
			mode = NodeFilterBlock
		}

		nodes := dedupeNodeNames(rule.Nodes)
		if len(nodes) == 0 {
			// 空规则没有任何作用，但留在库里会让列表页显示"3 条规则"
			// 却一个节点都不影响 —— 直接丢掉。
			continue
		}

		sortOrder := rule.SortOrder
		if sortOrder == 0 {
			sortOrder = int64(index)
		}

		if _, err := tx.Exec(`
			INSERT INTO node_filter_rules
				(filter_id, upstream_id, mode, nodes, sort_order, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?)`,
			filter.ID, rule.UpstreamID, mode, encodeNodeNames(nodes), sortOrder, now, now); err != nil {
			return NodeFilter{}, fmt.Errorf("store: 保存筛选规则失败：%w", err)
		}
	}

	if err := tx.Commit(); err != nil {
		return NodeFilter{}, fmt.Errorf("store: 保存筛选模板失败：%w", err)
	}

	return s.NodeFilterByID(filter.ID)
}

// DeleteNodeFilter 删除一份模板。调用方必须先看 NodeFilterUsage。
//
// 规则靠 ON DELETE CASCADE 一起走；引用它的套餐由 ON DELETE SET NULL 解绑
// —— 解绑之后那些套餐会退回"只用 allowed_nodes/blocked_nodes"的老行为。
func (s *Store) DeleteNodeFilter(filterID int64) error {
	if _, err := s.db.Exec(`DELETE FROM node_filters WHERE id = ?`, filterID); err != nil {
		return fmt.Errorf("store: 删除筛选模板失败：%w", err)
	}

	return nil
}

// SetNodeFilterEnabled 只改开关。
func (s *Store) SetNodeFilterEnabled(filterID int64, enabled bool) error {
	flag := 0
	if enabled {
		flag = 1
	}

	if _, err := s.db.Exec(
		`UPDATE node_filters SET enabled = ?, updated_at = ? WHERE id = ?`,
		flag, time.Now().Unix(), filterID); err != nil {
		return fmt.Errorf("store: 更新筛选模板失败：%w", err)
	}

	return nil
}

// ===========================================================================
// 小工具
// ===========================================================================

// duplicateNameError 把 SQLite 的 UNIQUE 冲突翻译成人话。
func duplicateNameError(err error, kind, name string) error {
	if err == nil {
		return nil
	}
	if strings.Contains(err.Error(), "UNIQUE constraint failed") {
		return fmt.Errorf("%s名称 %q 已存在", kind, name)
	}

	return fmt.Errorf("store: 保存%s失败：%w", kind, err)
}

// encodeNodeNames 把节点名列表存成 JSON 数组。
func encodeNodeNames(names []string) string {
	if len(names) == 0 {
		return "[]"
	}
	encoded, err := json.Marshal(names)
	if err != nil {
		return "[]"
	}

	return string(encoded)
}

// decodeNodeNames 解析库里的 JSON 数组。
//
// 容忍两种脏数据：空串（老库的默认值）与库里的字面量 "[]"。
func decodeNodeNames(raw string) []string {
	text := strings.TrimSpace(raw)
	if text == "" || text == "[]" || text == "null" {
		return nil
	}

	var names []string
	if err := json.Unmarshal([]byte(text), &names); err != nil {
		// 不是 JSON 数组就按"一行一个"解析：站长可能在旧输入框里
		// 手填过多行文本，那些数据不该因为格式变了就整条丢掉。
		for _, line := range strings.Split(text, "\n") {
			if name := strings.TrimSpace(line); name != "" {
				names = append(names, name)
			}
		}
	}

	out := make([]string, 0, len(names))
	for _, name := range names {
		if trimmed := strings.TrimSpace(name); trimmed != "" {
			out = append(out, trimmed)
		}
	}

	return out
}

// dedupeNodeNames 去空白、去重、保序。
func dedupeNodeNames(names []string) []string {
	seen := make(map[string]struct{}, len(names))
	out := make([]string, 0, len(names))
	for _, name := range names {
		trimmed := strings.TrimSpace(name)
		if trimmed == "" {
			continue
		}
		if _, exists := seen[trimmed]; exists {
			continue
		}
		seen[trimmed] = struct{}{}
		out = append(out, trimmed)
	}

	return out
}

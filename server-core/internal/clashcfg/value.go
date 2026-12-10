package clashcfg

import (
	"errors"
	"fmt"

	"gopkg.in/yaml.v3"
)

// NodeToValue 把 YAML 节点树转成通用的 Go 值（map / slice / 标量）。
//
// ===========================================================================
// 为什么需要它，而不是直接用 map[string]any 解 YAML
// ===========================================================================
// 改写管道必须走 `yaml.Node`：它保留键顺序与注释，改写后序列化回去
// 才不会把用户的配置搅乱。
//
// 但 sing-box 转换器是**另一种**消费方式：它只读取值、不写回 YAML，
// 输出是 JSON。对它来说键顺序无所谓（JSON 对象本来就无序），
// 而通用值上的类型断言比在节点树上到处 `mappingValue(...)` 好写得多。
//
// 所以两种消费方式各用各的表示，中间用这个函数搭桥 ——
// 而不是强行统一成一种，让两边都别扭。
//
// 类型映射：
//
//	!!str   → string
//	!!int   → int64（**不是** float64）
//	!!float → float64
//	!!bool  → bool
//	!!null  → nil
//	!!seq   → []any
//	!!map   → map[string]any
//
// 整数单独处理是有实际原因的：端口号、alterId、interval 都是整数，
// 若一律当 float64，转到 sing-box 配置里会变成 `443.0`，
// 而 sing-box 的 server_port 是整数类型，收到 `443.0` 会解析失败。
func NodeToValue(node *yaml.Node) (any, error) {
	if node == nil {
		return nil, nil
	}

	switch node.Kind {
	case yaml.DocumentNode:
		if len(node.Content) == 0 {
			return nil, nil
		}

		return NodeToValue(node.Content[0])

	case yaml.MappingNode:
		result := make(map[string]any, len(node.Content)/2)
		for index := 0; index+1 < len(node.Content); index += 2 {
			key := node.Content[index].Value

			value, err := NodeToValue(node.Content[index+1])
			if err != nil {
				return nil, err
			}
			result[key] = value
		}

		return result, nil

	case yaml.SequenceNode:
		result := make([]any, 0, len(node.Content))
		for _, item := range node.Content {
			value, err := NodeToValue(item)
			if err != nil {
				return nil, err
			}
			result = append(result, value)
		}

		return result, nil

	case yaml.ScalarNode:
		return scalarToValue(node)

	case yaml.AliasNode:
		return NodeToValue(node.Alias)

	default:
		return nil, fmt.Errorf("clashcfg: 不认识的 YAML 节点类型 %d", node.Kind)
	}
}

// ParseToValue 是 Parse + NodeToValue 的组合，供只需要读值的调用方使用。
func ParseToValue(body string) (map[string]any, error) {
	var document yaml.Node
	if err := yaml.Unmarshal([]byte(body), &document); err != nil {
		return nil, fmt.Errorf("clashcfg: 配置不是合法 YAML：%w", err)
	}

	value, err := NodeToValue(&document)
	if err != nil {
		return nil, err
	}

	mapping, ok := value.(map[string]any)
	if !ok {
		return nil, errors.New("clashcfg: 配置的顶层不是映射（key: value 结构）")
	}

	return mapping, nil
}

// scalarToValue 按 YAML 的标签决定标量的 Go 类型。
//
// 关键点是**按 Tag 而不是按字面猜**：YAML 的 `port: "443"` 与 `port: 443`
// 字面看不出区别，但前者是字符串、后者是整数。上游配置里两种写法都有，
// 而 sing-box 对 server_port 要求整数 —— 猜错就会生成非法配置。
func scalarToValue(node *yaml.Node) (any, error) {
	switch node.Tag {
	case "!!null":
		return nil, nil
	case "!!bool":
		var value bool
		if err := node.Decode(&value); err != nil {
			return nil, err
		}

		return value, nil
	case "!!int":
		var value int64
		if err := node.Decode(&value); err != nil {
			return nil, err
		}

		return value, nil
	case "!!float":
		var value float64
		if err := node.Decode(&value); err != nil {
			return nil, err
		}

		return value, nil
	default:
		return node.Value, nil
	}
}

/* ---------------------------------------------------------------- 取值辅助 */

// AsString 把值转成字符串，容忍数字与布尔。
//
// 上游配置里同一个字段可能是 `port: 443` 或 `port: "443"`，
// 调用方不该关心这个区别。
func AsString(value any) string {
	switch typed := value.(type) {
	case string:
		return typed
	case int64:
		return formatInt64(typed)
	case float64:
		return trimFloat(typed)
	case bool:
		if typed {
			return "true"
		}

		return "false"
	default:
		return ""
	}
}

// AsInt 把值转成整数，无法转换时返回 fallback。
func AsInt(value any, fallback int) int {
	switch typed := value.(type) {
	case int64:
		return int(typed)
	case float64:
		return int(typed)
	case string:
		parsed := 0
		seen := false
		for _, r := range typed {
			if r < '0' || r > '9' {
				break
			}
			parsed = parsed*10 + int(r-'0')
			seen = true
		}
		if seen {
			return parsed
		}
	}

	return fallback
}

// AsBool 把值转成布尔。
//
// YAML 里 `tls: true` 是布尔，但有的上游会写成 `tls: "true"`（字符串）。
// 只认布尔会让那类订阅的节点全部变成明文连接 —— 静默降级，很危险。
func AsBool(value any) bool {
	switch typed := value.(type) {
	case bool:
		return typed
	case string:
		lowered := typed
		return lowered == "true" || lowered == "1" || lowered == "yes"
	case int64:
		return typed != 0
	case float64:
		return typed != 0
	default:
		return false
	}
}

// AsStringList 把值转成字符串列表。
func AsStringList(value any) []string {
	items, ok := value.([]any)
	if !ok {
		return nil
	}

	result := make([]string, 0, len(items))
	for _, item := range items {
		if text := AsString(item); text != "" {
			result = append(result, text)
		}
	}

	return result
}

// AsMap 把值转成映射。
func AsMap(value any) map[string]any {
	mapping, _ := value.(map[string]any)

	return mapping
}

// GetPath 按路径取值，任一层缺失就返回 nil。
func GetPath(root map[string]any, keys ...string) any {
	var current any = root

	for _, key := range keys {
		mapping, ok := current.(map[string]any)
		if !ok {
			return nil
		}
		current = mapping[key]
	}

	return current
}

func formatInt64(value int64) string {
	if value == 0 {
		return "0"
	}

	negative := value < 0
	if negative {
		value = -value
	}

	var digits []byte
	for value > 0 {
		digits = append([]byte{byte('0' + value%10)}, digits...)
		value /= 10
	}

	if negative {
		return "-" + string(digits)
	}

	return string(digits)
}

// trimFloat 输出不带指数的浮点字符串。
//
// 用 'f' 而不是默认的 'g'：后者对 1000000 会输出 "1e+06"，
// 而配置里的数字字段变成科学计数法会让内核解析失败。
func trimFloat(value float64) string {
	formatted := fmt.Sprintf("%f", value)

	// 去掉尾随的 0 与孤立的小数点
	for len(formatted) > 0 && formatted[len(formatted)-1] == '0' {
		formatted = formatted[:len(formatted)-1]
	}
	if len(formatted) > 0 && formatted[len(formatted)-1] == '.' {
		formatted = formatted[:len(formatted)-1]
	}

	return formatted
}

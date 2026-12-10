package main

// 本文件放**所有子命令共用**的小工具。
//
// 为什么单独一个文件：早期版本把字段读取辅助函数在 verify.go 与 migrate.go
// 里各写了一份，只有参数名不同。两份实现迟早会漂移，而漂移的症状很隐蔽 ——
// 同一个字段"校验时读得出、迁移时读不出"，于是校验报告说没问题、
// 迁移却悄悄丢了值。共用一份就从根上排除了这种可能。
//
// 这些函数的共同前提：**现有 PHP 面板的数据没有类型保证**。
// 文档存储里同一个字段在不同记录上可能是字符串、数字、布尔或 null，
// 所以每个读取函数都必须容忍全部形态，并对不认识的情况给出明确兜底，
// 而不是 panic 或返回零值假装成功。

import (
	"encoding/json"
	"os"
	"strconv"
	"strings"
)

// stringField 读一个字符串字段，容忍数字与布尔。
//
// 数字要转成字符串是有实际原因的：`login_attempts` 的 key 在 PHP 里
// 可能被 JSON 编码成数字（PHP 的关联数组键是整数时 json_encode 会输出数字键），
// 而 Go 解出来就是 float64。不转换的话这些记录会被当成"没有 key"丢掉。
func stringField(fields map[string]any, key, fallback string) string {
	switch typed := fields[key].(type) {
	case string:
		if typed != "" {
			return typed
		}
	case float64:
		if typed == float64(int64(typed)) {
			return strconv.FormatInt(int64(typed), 10)
		}

		return strconv.FormatFloat(typed, 'f', -1, 64)
	case bool:
		return strconv.FormatBool(typed)
	}

	return fallback
}

func intField(fields map[string]any, key string) int {
	return intFieldDefault(fields, key, 0)
}

func intFieldDefault(fields map[string]any, key string, fallback int) int {
	switch typed := fields[key].(type) {
	case float64:
		return int(typed)
	case string:
		if parsed, err := strconv.Atoi(strings.TrimSpace(typed)); err == nil {
			return parsed
		}
	case bool:
		if typed {
			return 1
		}

		return 0
	}

	return fallback
}

func int64Field(fields map[string]any, key string) int64 {
	switch typed := fields[key].(type) {
	case float64:
		return int64(typed)
	case string:
		if parsed, err := strconv.ParseInt(strings.TrimSpace(typed), 10, 64); err == nil {
			return parsed
		}
	case bool:
		if typed {
			return 1
		}
	}

	return 0
}

func intFieldPtr(fields map[string]any, key string) *int64 {
	value := int64Field(fields, key)
	if value == 0 {
		return nil
	}

	return &value
}

// jsonField 把可能是字符串或结构化 JSON 的字段统一成 JSON 文本。
//
// 现有数据里这些字段有两种存法：JSON 字符串（"[]"）或已经解析后的数组/对象。
// 新库统一存 JSON 文本，两种都要能转换。
func jsonField(fields map[string]any, key string) string {
	value, ok := fields[key]
	if !ok || value == nil {
		return ""
	}

	switch typed := value.(type) {
	case string:
		trimmed := strings.TrimSpace(typed)
		if trimmed == "" {
			return ""
		}
		// 已经是合法 JSON 就直接用；否则包成 JSON 字符串。
		// 不包裹的话会产生一段无法解析的内容，而下游 json.Unmarshal 会失败 ——
		// 那时已经离出错点很远了，很难定位。
		if json.Valid([]byte(trimmed)) {
			return trimmed
		}

		encoded, _ := json.Marshal(trimmed)

		return string(encoded)
	default:
		encoded, err := json.Marshal(typed)
		if err != nil {
			return ""
		}

		return string(encoded)
	}
}

// defaultStorage 解析默认数据目录：CNCP_STORAGE 环境变量优先，
// 其次兼容旧面板时代的 CLASH_PANEL_STORAGE 变量名，最后落在 ./storage。
// 原先定义在迁移工具（verify.go）里；迁移工具移除后 serve/admin 仍要用它。
func defaultStorage() string {
	if fromEnv := os.Getenv("CNCP_STORAGE"); fromEnv != "" {
		return fromEnv
	}
	if fromEnv := os.Getenv("CLASH_PANEL_STORAGE"); fromEnv != "" {
		return fromEnv
	}

	return "storage"
}

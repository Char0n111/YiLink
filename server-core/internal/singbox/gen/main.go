package main

// 这个小工具把夹具转成 sing-box 配置并打印出来，供人工用真实内核核对。
// 用法：go run ./internal/singbox/testdata/gen > /tmp/config.json
//
// 它不参与构建产物（不是主程序的一部分），只是排查时的便利工具。

import (
	"fmt"
	"os"

	"github.com/cupzz/cncp-server/internal/singbox"
)

func main() {
	body, err := os.ReadFile(os.Args[1])
	if err != nil {
		fmt.Fprintln(os.Stderr, "读取失败：", err)
		os.Exit(1)
	}

	result, err := singbox.Convert(string(body))
	if err != nil {
		fmt.Fprintln(os.Stderr, "转换失败：", err)
		os.Exit(1)
	}

	for _, warning := range result.Warnings {
		fmt.Fprintln(os.Stderr, "警告：", warning)
	}

	fmt.Print(result.Config)
}

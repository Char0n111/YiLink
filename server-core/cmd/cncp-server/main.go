// Command cncp-server 是 Clash 节点分发服务端的单一可执行文件。
//
// 所有子命令都在一个二进制里，部署时只需要传一个文件 + 一个 systemd unit：
//
//	cncp-server serve           启动 HTTP 服务（客户端 API + 用户自助页 + 管理后台）
//	cncp-server version          打印版本
//
// 设计取舍：不引入任何 Web 框架与 ORM。标准库的 net/http（Go 1.22+ 的
// 方法+通配符路由）、html/template、database/sql 已经够用，少一层依赖就少一层
// 在 CentOS 上出问题的可能。
package main

import (
	"fmt"
	"os"
)

// version 由构建脚本用 -ldflags 注入。
var version = "dev"

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}

	var err error

	switch os.Args[1] {
	case "serve":
		err = runServe(os.Args[2:])
	case "version", "-v", "--version":
		fmt.Printf("cncp-server %s\n", version)
	case "help", "-h", "--help":
		usage()
	default:
		fmt.Fprintf(os.Stderr, "未知子命令：%s\n\n", os.Args[1])
		usage()
		os.Exit(2)
	}

	if err != nil {
		fmt.Fprintf(os.Stderr, "错误：%v\n", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprint(os.Stderr, `cncp-server — Clash 节点分发服务端

用法：
  cncp-server <子命令> [参数]

子命令：
  serve           启动 HTTP 服务
  admin           管理命令（账号 / 套餐 / 设备 / 上游 / 站点设置）
  version         打印版本
  help            显示本帮助

常用参数：
  --storage <目录>   数据目录（默认 ./storage 或 $CNCP_STORAGE）
  --config <文件>    配置文件（默认 <storage>/config.json）

管理命令帮助：
  cncp-server admin help
`)
}

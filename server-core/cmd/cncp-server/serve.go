package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/cupzz/cncp-server/internal/cncp"
	"github.com/cupzz/cncp-server/internal/store"
	"github.com/cupzz/cncp-server/internal/upstream"
)

// runServe 启动 HTTP 服务。
//
// ===========================================================================
// 关于会话令牌与 Cookie —— 这里刻意**只用 Bearer，不用 Cookie**
// ===========================================================================
// 客户端（Windows / 安卓）是原生应用，它们用 Authorization: Bearer 头传令牌。
// 面向浏览器的用户自助页需要另一套（HttpOnly Cookie + CSRF），
// 那一套在下一阶段随自助页一起加。
//
// 现在不混着做，是因为两套凭据体系一旦在同一个域名下共存，
// 最容易出的问题是 **CSRF**：浏览器会自动带上 Cookie，
// 于是客户端的 POST 接口可能被第三方页面诱导发起。
// 分开实现时这条风险根本不存在。
func runServe(args []string) error {
	flags := flag.NewFlagSet("serve", flag.ContinueOnError)
	listen := flags.String("listen", "127.0.0.1:8080", "监听地址")
	storageDir := flags.String("storage", defaultStorage(), "数据目录（新库所在处）")
	baseURL := flags.String("base-url", "", "站点对外地址（用于 meta 里的注册链接）")
	allowPrivate := flags.Bool("allow-private-upstream", false,
		"允许上游地址指向内网（**仅用于测试**：上游桩跑在 127.0.0.1 上）")
	trustProxy := flags.Bool("trust-proxy-headers", false,
		"采信 X-Forwarded-For / X-Real-IP。**只有在受信任的反向代理之后才该打开** —— "+
			"这些头客户端可以伪造，而它们被用作登录限速的 key")
	logLevel := flags.String("log-level", "info", "日志级别：debug / info / warn / error")
	if err := flags.Parse(args); err != nil {
		return err
	}

	setupLogging(*logLevel)

	// 把 -ldflags 注入的版本号交给后台，显示在侧栏底部与登录页脚。
	// 站长判断"这次到底换没换"靠的就是这行字，没它只能靠猜。

	dataPath := filepath.Join(*storageDir, "cncp.db")

	if _, err := os.Stat(dataPath); err != nil {
		// ⚠️ 这里原来让人去跑 `cncp-server migrate` —— 而那个子命令在当前
		// 源码里**根本不存在**。照做的站长只会拿到"未知子命令"，然后卡住。
		// 现在的说法是确实可行的两条路：换到已有数据目录，或先把目录建出来。
		return fmt.Errorf(
			"找不到数据库 %s。\n"+
				"  1) 如果数据在别的目录：用 --storage <那个目录> 启动\n"+
				"  2) 如果是全新实例：先建好目录，再用 --storage 指过去（首次启动会自动建库）\n"+
				"  当前目录：%s",
			dataPath, *storageDir)
	}

	data, err := store.Open(dataPath)
	if err != nil {
		return err
	}
	defer data.Close()

	// 启动自检：把各表行数打出来。
	// 运维时"服务起来了但没有数据"和"服务起来了且有数据"是完全不同的状态，
	// 而日志里只有一行 "listening" 的话看不出区别。
	if counts, err := data.CountAll(); err == nil {
		slog.Info("数据库已就绪",
			"path", dataPath,
			"accounts", counts["accounts"],
			"devices", counts["devices"],
			"sessions", counts["client_sessions"],
			"upstreams", counts["upstreams"],
		)
	}

	if *allowPrivate {
		// 这条必须显眼：它把 SSRF 防护关掉了，生产环境绝不能开。
		slog.Warn("**已关闭上游 SSRF 防护**（--allow-private-upstream）。这只应出现在测试环境。")
	}

	// 修掉早期邀请码生成器写坏时留下的那批码（形如 "22222222"）。
	//
	// 放在启动路径上而不是做成一个要手动跑的命令：那批码可被任何人猜到，
	// 留着就是把邀请奖励敞开；而站长不会知道自己身上有这种码
	// （它的表现只是"邀请码看起来怪怪的"）。幂等，没坏码时什么都不做。
	if repaired, err := data.RepairDegenerateInviteCodes(); err != nil {
		// 失败不能拦住启动：它只是个清理动作。
		slog.Warn("修复异常邀请码失败（不影响启动）", "error", err)
	} else if repaired > 0 {
		slog.Warn("已替换形态异常的邀请码",
			"count", repaired,
			"原因", "这些码是早期生成器 bug 的产物（八个字符全相同），任何人都能猜到")
	}

	fetchClient := upstream.New(upstream.Options{AllowPrivateAddresses: *allowPrivate})
	service := cncp.NewService(data, fetchClient, *allowPrivate)

	siteURL := *baseURL
	if siteURL == "" {
		siteURL = "http://" + *listen
	}

	mux := http.NewServeMux()
	cncp.NewHandler(service, siteURL, *trustProxy).Register(mux)

	// `/api/*` 管理接口（站长的脚本/外部工具用，令牌鉴权；PHP 面板时代的同一套，已完全 Go 化）。
	//
	// 与 `/api/v1/*` 是两套独立的东西：那套是客户端协议，这套是管理接口。
	// 未配置 api_token_hash 时它一律返回 403 api_disabled —— 与现有实现一致，
	// 所以"没配令牌"就等于"这个接口关着"，不会意外暴露成开放接口。

	// 健康检查：给 nginx / systemd 用的。
	// 只回一个极小的响应体，且**不触碰数据库** —— 健康检查不该成为
	// 数据库压力的来源，也不该在数据库慢的时候被拖住而误报"服务已死"。
	mux.HandleFunc("GET /healthz", func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "text/plain; charset=utf-8")
		writer.WriteHeader(http.StatusOK)
		_, _ = writer.Write([]byte("ok\n"))
	})

	server := &http.Server{
		Addr:    *listen,
		Handler: mux,
		// 超时全都要设。没有它们，一个慢客户端就能占住一个连接不放 ——
		// Go 的默认值是"永不超时"，这在公网上等于把连接数交给攻击者控制。
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    16 * 1024,
	}

	listener, err := net.Listen("tcp", *listen)
	if err != nil {
		return fmt.Errorf("无法监听 %s：%w", *listen, err)
	}

	slog.Info("服务已启动",
		"listen", listener.Addr().String(),
		"siteURL", siteURL,
		"protocol", cncp.Protocol,
	)

	// 后台清理任务：过期的会话、nonce、限速记录。
	//
	// 不做这件事的表会无限增长。现有 PHP 实现的 config_nonces 就是从不清的 ——
	// 一个持续被调用的面板会把它撑大，而没人会注意到，
	// 直到某天查询开始变慢。
	cleanupCtx, stopCleanup := context.WithCancel(context.Background())
	defer stopCleanup()

	go runCleanup(cleanupCtx, data)

	// 在线人数采样：统计页的「每日峰值在线」靠它。
	go runOnlinePeak(cleanupCtx, data)

	// 优雅退出：收到 SIGTERM/SIGINT 后停止接受新连接，
	// 给在途请求 15 秒完成。systemd 与 docker 都发 SIGTERM，
	// 不处理它的后果是每次重启都掐断正在取配置的客户端。
	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)

		signals := make(chan os.Signal, 1)
		signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM)
		received := <-signals

		slog.Info("收到退出信号，开始优雅关闭", "signal", received.String())
		stopCleanup()

		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()

		if err := server.Shutdown(ctx); err != nil {
			slog.Error("优雅关闭超时，强制退出", "error", err)
			_ = server.Close()
		}
	}()

	if err := server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("服务异常退出：%w", err)
	}

	<-shutdownDone
	slog.Info("服务已停止")

	return nil
}

// runOnlinePeak 每分钟记一次当前在线人数，按天留下峰值。
//
// 为什么要常驻采样：峰值是"当时没人看就永远没有"的量。事后算不出来 ——
// connection_cursor 只保留每台设备的**最近一次**心跳，昨天的曲线翻不回来。
// 一分钟一次的成本是每小时 60 条按主键的小查询，可以忽略；
// 换来的是站长最关心的那个数：昨天最高同时在多少人。
func runOnlinePeak(ctx context.Context, data *store.Store) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()

	sample := func() {
		now := time.Now()
		day := now.Format("2006-01-02")

		// 与后台「当前在线」页用同一个 5 分钟窗口。
		// 两个地方口径不一致的后果很具体：统计页写着"现在在线 12 人"，
		// 峰值图的今天却是 8 —— 站长会以为峰值图是坏的。
		users, err := data.OnlineUsers(now.Add(-5*time.Minute).Unix(), day)
		if err != nil {
			slog.Warn("采样在线人数失败", "error", err)
			return
		}

		if err := data.RecordOnlinePeak(day, len(users), now.Unix()); err != nil {
			slog.Warn("记录在线峰值失败", "error", err)
		}
	}

	// 先立刻采一次：刚启动时站点可能已经有一批在线设备，
	// 等满一分钟才采会白丢这一分钟的峰值（而这个数只增不减，丢了就没了）。
	sample()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			sample()
		}
	}
}

// runCleanup 定期清理过期数据。
func runCleanup(ctx context.Context, data *store.Store) {
	ticker := time.NewTicker(10 * time.Minute)
	defer ticker.Stop()

	clean := func() {
		now := time.Now()

		if removed, err := data.DeleteExpiredSessions(now.Unix()); err != nil {
			slog.Warn("清理过期会话失败", "error", err)
		} else if removed > 0 {
			slog.Info("已清理过期会话", "count", removed)
		}

		// nonce 只需要在防重放窗口内有意义
		if removed, err := data.DeleteOldNonces(now.Add(-cncp.NonceWindow).Unix()); err != nil {
			slog.Warn("清理过期 nonce 失败", "error", err)
		} else if removed > 0 {
			slog.Debug("已清理过期 nonce", "count", removed)
		}

		// 限速记录保留 24 小时（远超 15 分钟的窗口，便于事后排查）
		if removed, err := data.DeleteOldRateEvents(now.Add(-24 * time.Hour).Unix()); err != nil {
			slog.Warn("清理限速记录失败", "error", err)
		} else if removed > 0 {
			slog.Debug("已清理限速记录", "count", removed)
		}

		// 邮箱验证码：过期之后再留 24 小时。
		//
		// ===========================================================================
		// 为什么不能"一过期就删"
		// ===========================================================================
		// 这张表同时承担**限速**职责：「60 秒内不能重发」「每邮箱每天最多几条」
		// 都是靠数这张表里的行（见 store.CountEmailCodesSince / LatestEmailCodeAt）。
		// 过期即删的话，用户等码过期之后立刻就能再来一条，
		// 而"每天最多 10 条"也会因为旧行被删而永远数不到 10。
		//
		// 留 24 小时能覆盖"每日上限"的那个窗口。一张验证码表一天最多几百行，
		// 留一天完全不是负担。
		//
		// ⚠️ 这一段是**后补的**：加 email_codes 表时忘了把清理挂上，
		// 而忘了的后果不会报错、只会让表慢慢涨 —— 所以每个新表都要问一句
		// "它有没有人清"。
		if removed, err := data.DeleteExpiredEmailCodes(now.Add(-24 * time.Hour).Unix()); err != nil {
			slog.Warn("清理过期验证码失败", "error", err)
		} else if removed > 0 {
			slog.Debug("已清理过期验证码", "count", removed)
		}

		// 统计历史：usage_daily / connection_daily 保留 400 天（够看一整年）。
		//
		// 与验证码那张表不同，这两张表**没有限速之类的副作用**，纯粹是历史数据，
		// 所以保留期可以大方一点。留 400 天是为了让"去年这个时候"也还能查到，
		// 而不是刚好卡在 365 天前被删掉。
		//
		// ⚠️ 每个新增的表都要问一句"它有没有人清" —— email_codes 那次就漏了。
		cutoff := now.AddDate(0, 0, -400).Format("2006-01-02")
		if removed, err := data.DeleteOldDailyStats(cutoff); err != nil {
			slog.Warn("清理统计历史失败", "error", err)
		} else if removed > 0 {
			slog.Debug("已清理统计历史", "count", removed)
		}
	}

	// 启动时先清一次：进程可能停了很久，积压的过期数据没必要等到第一个 tick
	clean()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			clean()
		}
	}
}

// setupLogging 配置结构化日志。
//
// 用 slog 的 JSON handler 而不是文本：日志会被 systemd 收集，
// 而 JSON 能被直接检索（"查出所有 account=xxx 的记录"），
// 文本日志只能靠 grep 拼正则。
func setupLogging(level string) {
	var parsed slog.Level
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "debug":
		parsed = slog.LevelDebug
	case "warn", "warning":
		parsed = slog.LevelWarn
	case "error":
		parsed = slog.LevelError
	default:
		parsed = slog.LevelInfo
	}

	handler := slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: parsed})
	slog.SetDefault(slog.New(handler))
}

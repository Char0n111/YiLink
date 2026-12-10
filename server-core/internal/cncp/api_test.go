package cncp_test

import (
	"bytes"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/cupzz/cncp-server/internal/cncp"
	"github.com/cupzz/cncp-server/internal/cncpcrypto"
	"github.com/cupzz/cncp-server/internal/store"
	"github.com/cupzz/cncp-server/internal/upstream"
)

// ===========================================================================
// cncp/v1 的端到端测试
// ===========================================================================
// 走**真实 HTTP**（httptest）而不是直接调业务方法。
//
// 理由：字段名、状态码、错误码这三样东西的错误，只有经过
// JSON 序列化与路由才能暴露。直接调 `service.Login()` 测不出
// "响应里少了 deviceId 字段"或"注册返回了 200 而不是 201" ——
// 而这两类问题会让所有客户端立刻坏掉。
//
// 上游用的是本地桩服务器，通过 upstream.Options.AllowPrivateAddresses
// 放行 —— 生产环境的 SSRF 防护在 upstream 包自己的测试里有覆盖。

// testEnv 是一次测试所需的全部上下文。
type testEnv struct {
	server *httptest.Server
	data   *store.Store
	// service 是业务层实例。多数用例走 HTTP 就够了，但有些行为
	// （比如"注册送套餐"的配置读取）在 Service 上直接测更清楚。
	service    *cncp.Service
	accountID  string
	password   string
	deviceID   string
	devicePriv []byte
	grantID    string
	// upstreamURL 是上游桩的地址，供"公开订阅链接自带地址"的用例使用。
	upstreamURL string

	// 下面是缓存用例（upstreamcache_test.go）要用的可观测点。
	// upstreamHits 数的是上游被**真实请求**的次数 —— 缓存命中时它不该增加。
	upstreamHits *atomic.Int64
	// upstreamBody 可换，用来验证后台刷新真的把新内容换了进来。
	upstreamBody *atomic.Value
	// upstreamDown 置 true 后上游返回 500。
	upstreamDown *atomic.Bool
}

const testPassword = "TestPassword123"

func setupEnv(t *testing.T) *testEnv {
	t.Helper()

	dir := t.TempDir()

	// ---- 上游桩：一份最小的可用 Clash 配置 ----
	//
	// 正文与「上游是否可用」做成可变的，供缓存相关的用例使用
	// （见 upstreamcache_test.go）：那里需要
	//   · 数上游被真实请求了几次（hits）
	//   · 换一份正文，验证后台刷新确实把新内容换了进来
	//   · 把上游打成 500，验证"有旧副本时不该因为上游抖动就连不上"
	defaultUpstreamBody := `proxies:
  - {name: "香港 01", type: ss, server: hk1.example.com, port: 443, cipher: aes-256-gcm, password: p1}
  - {name: "香港 02 [倍率 2.0]", type: ss, server: hk2.example.com, port: 443, cipher: aes-256-gcm, password: p2}
  - {name: "过期 剩余 1 天", type: ss, server: exp.example.com, port: 443, cipher: aes-256-gcm, password: p3}
proxy-groups:
  - {name: "节点选择", type: select, proxies: ["香港 01", "香港 02 [倍率 2.0]", "过期 剩余 1 天", DIRECT]}
rules:
  - MATCH,节点选择
`
	upstreamBody := &atomic.Value{}
	upstreamBody.Store(defaultUpstreamBody)
	upstreamHits := &atomic.Int64{}
	upstreamDown := &atomic.Bool{}

	upstreamServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		w.Header().Set("Content-Type", "text/yaml")
		// 顺带返回用量头，验证统计链路
		w.Header().Set("subscription-userinfo", "upload=1000; download=2000; total=1073741824; expire=1893456000")

		if upstreamDown.Load() {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, "upstream is down")

			return
		}

		_, _ = io.WriteString(w, upstreamBody.Load().(string))
	}))
	t.Cleanup(upstreamServer.Close)

	// ---- 数据库 ----
	data, err := store.Open(filepath.Join(dir, "cncp.db"))
	if err != nil {
		t.Fatalf("打开数据库失败：%v", err)
	}
	t.Cleanup(func() { data.Close() })

	// 上游地址加密后落库
	if err := data.UpsertUpstream(store.Upstream{
		ID: 1, Name: "测试线路", URL: upstreamServer.URL + "/sub",
		Enabled: true, ServiceStatus: "normal",
	}); err != nil {
		t.Fatalf("写入上游失败：%v", err)
	}

	// 改写档案：排除"过期"节点 —— 用来验证改写链路真的生效
	profileID, err := data.CreateRewriteProfile(store.RewriteProfile{
		Name:            "测试档案",
		ExcludedProxies: `["过期"]`,
		ShowTrafficNode: true,
		ShowExpireNode:  true,
	})
	if err != nil {
		t.Fatalf("写入改写档案失败：%v", err)
	}

	hash, err := bcrypt.GenerateFromPassword([]byte(testPassword), bcrypt.MinCost)
	if err != nil {
		t.Fatalf("生成口令哈希失败：%v", err)
	}

	accountID := "tester@example.com"
	if err := data.UpsertAccount(store.Account{
		AccountID: accountID, Email: accountID, QQ: "3547572381",
		PasswordHash: string(hash), Status: "active",
	}); err != nil {
		t.Fatalf("写入账号失败：%v", err)
	}

	// 套餐：设备上限 2
	grantID := "g_testgrant0001"
	upstreamID := int64(1)
	if err := data.InsertAccountPlan(store.AccountPlan{
		AccountID:         accountID,
		GrantID:           grantID,
		FromPlanTemplate:  false,
		Title:             "测试套餐",
		PlanName:          "test",
		ServiceStatus:     "normal",
		ExpiresAt:         time.Now().Add(30 * 24 * time.Hour).Unix(),
		DeviceLimit:       2,
		TrafficLimitBytes: 100 * 1024 * 1024 * 1024,
		RewriteProfileID:  &profileID,
		UpstreamID:        &upstreamID,
	}); err != nil {
		t.Fatalf("写入套餐失败：%v", err)
	}


	// ---- 服务 ----
	fetchClient := upstream.New(upstream.Options{AllowPrivateAddresses: true})
	service := cncp.NewService(data, fetchClient, true)

	mux := http.NewServeMux()
	cncp.NewHandler(service, "https://panel.example.com", false).Register(mux)

	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)

	// ---- 客户端设备密钥 ----
	privateKey, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("生成设备密钥失败：%v", err)
	}

	return &testEnv{
		server:      server,
		data:        data,
		service:     service,
		accountID:   accountID,
		password:    testPassword,
		deviceID:    "d_" + hex.EncodeToString(randomBytes(t, 16)),
		devicePriv:  privateKey.Bytes(),
		grantID:     grantID,
		upstreamURL: upstreamServer.URL + "/sub",

		upstreamHits: upstreamHits,
		upstreamBody: upstreamBody,
		upstreamDown: upstreamDown,
	}
}

func randomBytes(t *testing.T, n int) []byte {
	t.Helper()

	buffer := make([]byte, n)
	if _, err := rand.Read(buffer); err != nil {
		t.Fatalf("生成随机数失败：%v", err)
	}

	return buffer
}

// call 发一个请求并解析响应。
func (e *testEnv) call(t *testing.T, method, path string, payload any, token string) (int, map[string]any) {
	t.Helper()

	return e.callUA(t, method, path, payload, token, "")
}

// callUA 与 call 相同，但可以带一个自定义 User-Agent。
//
// 完整性校验是**按客户端版本**决定的（见 integrity.go），所以那几条用例
// 必须能模拟"某个版本的客户端来请求 meta"。
func (e *testEnv) callUA(t *testing.T, method, path string, payload any, token, userAgent string) (int, map[string]any) {
	t.Helper()

	var body io.Reader
	if payload != nil {
		encoded, err := json.Marshal(payload)
		if err != nil {
			t.Fatalf("序列化请求失败：%v", err)
		}
		body = bytes.NewReader(encoded)
	}

	request, err := http.NewRequest(method, e.server.URL+path, body)
	if err != nil {
		t.Fatalf("构造请求失败：%v", err)
	}
	if payload != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	if userAgent != "" {
		request.Header.Set("User-Agent", userAgent)
	}

	response, err := e.server.Client().Do(request)
	if err != nil {
		t.Fatalf("请求失败：%v", err)
	}
	defer response.Body.Close()

	raw, _ := io.ReadAll(response.Body)

	var decoded map[string]any
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &decoded); err != nil {
			t.Fatalf("%s %s 的响应不是合法 JSON：%v\n%s", method, path, err, raw)
		}
	}

	return response.StatusCode, decoded
}

// callRaw 发一个请求并返回**原始正文**（不按 JSON 解析）。
//
// 公开订阅 `/s/{slug}` 返回的是 YAML / 纯文本，用 call() 会因为
// "响应不是合法 JSON" 直接 t.Fatalf —— 那样测不出这条路由的任何东西。
func (e *testEnv) callRaw(t *testing.T, method, path, token string) (int, string, http.Header) {
	t.Helper()

	request, err := http.NewRequest(method, e.server.URL+path, nil)
	if err != nil {
		t.Fatalf("构造请求失败：%v", err)
	}
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	// 真实客户端会带 UA；它参与用量基线的指纹计算。
	request.Header.Set("User-Agent", "FlClash/v0.8.92 clash-verge Platform/windows")

	response, err := e.server.Client().Do(request)
	if err != nil {
		t.Fatalf("请求失败：%v", err)
	}
	defer response.Body.Close()

	raw, _ := io.ReadAll(response.Body)

	return response.StatusCode, string(raw), response.Header
}

func (e *testEnv) getRaw(t *testing.T, path string) (int, string, http.Header) {
	t.Helper()

	return e.callRaw(t, http.MethodGet, path, "")
}

// registerDevice 只注册设备公钥，不登录。
//
// 真实客户端就是这样：启动时先注册设备（那时还没有任何凭据），
// 用户登录后再由服务端把设备认领到账号名下。
func (e *testEnv) registerDevice(t *testing.T) {
	t.Helper()

	e.registerDeviceWithVersion(t, "1.0.0")
}

// registerDeviceWithVersion 注册设备，并声明客户端版本。
//
// 单独抽出来是为了测「在线用户」页的版本展示（见 deviceversion_test.go）：
// 真实客户端每次启动都会注册一遍，版本号就是在这一步上报的。
func (e *testEnv) registerDeviceWithVersion(t *testing.T, appVersion string) {
	t.Helper()

	publicKey, err := ecdh.X25519().NewPrivateKey(e.devicePriv)
	if err != nil {
		t.Fatalf("构造设备公钥失败：%v", err)
	}

	status, response := e.call(t, http.MethodPost, "/api/v1/devices/register", map[string]any{
		"deviceId":   e.deviceID,
		"keyId":      cncpcrypto.PublicKeyID(publicKey.PublicKey().Bytes()),
		"publicKey":  base64.StdEncoding.EncodeToString(publicKey.PublicKey().Bytes()),
		"name":       "测试设备",
		"platform":   "windows",
		"appVersion": appVersion,
	}, "")
	if status != http.StatusCreated {
		t.Fatalf("注册设备应返回 201，实际 %d：%v", status, response)
	}
}

// registerAndLogin 走完注册设备 + 登录。
func (e *testEnv) registerAndLogin(t *testing.T) string {
	t.Helper()

	e.registerDevice(t)

	status, response := e.call(t, http.MethodPost, "/api/v1/auth/login", map[string]any{
		"email":    e.accountID,
		"password": e.password,
		"deviceId": e.deviceID,
	}, "")
	if status != http.StatusOK {
		t.Fatalf("登录应返回 200，实际 %d：%v", status, response)
	}

	data, _ := response["data"].(map[string]any)
	token, _ := data["token"].(string)
	if token == "" {
		t.Fatalf("登录响应里没有 token：%v", response)
	}

	return token
}

/* ------------------------------------------------------------------ 测试 */

// ===========================================================================
// /api/v1/account 的**字段类型**是既有客户端的契约
// ===========================================================================
// 为什么专门测类型而不是测值：Windows 客户端是**强类型**反序列化
// （System.Text.Json + `string?` / `long?` 属性）。字段类型不对时
// 不是"这个字段显示不出来"，而是**整个响应解析失败** ——
// 客户端拿不到账号信息，界面上表现为"没有套餐"，而套餐其实是好的。
//
// 线上真出过一次：`device.activatedAt` 发的是 Unix 数字，
// 而 PHP 面板发的是 `gmdate('c')` 字符串、客户端也按字符串声明。
// 结果有套餐的用户点「连接」被告知"还没有可用的套餐"。
//
// 所以这些字段的类型必须**逐个钉住**，改服务端时才能立刻发现。
func TestAccountWireTypesMatchClients(t *testing.T) {
	env := setupEnv(t)
	token := env.registerAndLogin(t)

	status, response := env.call(t, http.MethodGet, "/api/v1/account", nil, token)
	if status != http.StatusOK {
		t.Fatalf("/account 应 200，实际 %d：%v", status, response)
	}

	data, _ := response["data"].(map[string]any)

	// --- device.activatedAt：ISO-8601 字符串或 null ---
	device, _ := data["device"].(map[string]any)
	if device == nil {
		t.Fatal("响应里没有 device 对象")
	}

	activatedAt, exists := device["activatedAt"]
	if !exists {
		t.Fatal("device.activatedAt 字段必须存在（老客户端会读它）")
	}

	// 登录时设备已被自动激活，所以这里必须是**非空字符串**。
	// 这句是防止下面的类型断言落空：字段为 null 时类型检查会被跳过，
	// 那样就测不出"服务端发了数字"这个 bug。
	if device["status"] == "active" && activatedAt == nil {
		t.Error("已激活的设备必须有 activatedAt 时间戳（否则这条测试测不到类型问题）")
	}

	if activatedAt != nil {
		text, ok := activatedAt.(string)
		if !ok {
			t.Errorf("device.activatedAt 必须是 ISO-8601 字符串或 null（PHP 发的是 gmdate('c')），实际 %T = %v",
				activatedAt, activatedAt)
		} else if !strings.Contains(text, "T") {
			t.Errorf("device.activatedAt 不是 ISO-8601 时间：%q", text)
		}
	}

	// --- 其余字段的基本类型 ---
	if _, ok := device["deviceId"].(string); !ok {
		t.Errorf("device.deviceId 应是字符串，实际 %T", device["deviceId"])
	}
	if _, ok := device["isCurrent"].(bool); !ok {
		t.Errorf("device.isCurrent 应是布尔，实际 %T", device["isCurrent"])
	}
	if _, ok := data["email"].(string); !ok {
		t.Errorf("email 应是字符串，实际 %T", data["email"])
	}
	if _, ok := data["activeDevices"].(float64); !ok {
		t.Errorf("activeDevices 应是数字（JSON 反序列化成 float64），实际 %T", data["activeDevices"])
	}
	if _, ok := data["notice"].(string); !ok {
		t.Errorf("notice 应是字符串（没有套餐时给提示语），实际 %T", data["notice"])
	}
	if _, ok := data["serverTime"].(float64); !ok {
		t.Errorf("serverTime 应是数字，实际 %T", data["serverTime"])
	}

	// --- plans[*]：客户端按 string / long / double / null 声明 ---
	plans, _ := data["plans"].([]any)
	if len(plans) == 0 {
		t.Fatal("测试环境里应当已经分配了套餐")
	}

	plan, _ := plans[0].(map[string]any)
	for field, kind := range map[string]string{
		"id":            "string",
		"title":         "string",
		"expiresAt":     "string",
		"canConnect":    "bool",
		"serviceStatus": "string",
	} {
		if _, ok := plan[field]; !ok {
			t.Errorf("plans[0].%s 字段缺失", field)
			continue
		}

		valid := false
		switch kind {
		case "string":
			_, valid = plan[field].(string)
		case "bool":
			_, valid = plan[field].(bool)
		}
		if !valid {
			t.Errorf("plans[0].%s 应是 %s，实际 %T = %v", field, kind, plan[field], plan[field])
		}
	}

	// denyReason 必须存在（可以是 null）—— 客户端用"字段在不在"判断，
	// 少了它会把"没问题"显示成未知状态。
	if _, exists := plan["denyReason"]; !exists {
		t.Error("plans[0].denyReason 字段必须存在（可以是 null）")
	}
}

func TestMetaIsPublicAndLeaksNothing(t *testing.T) {
	env := setupEnv(t)

	status, response := env.call(t, http.MethodGet, "/api/v1/meta", nil, "")
	if status != http.StatusOK {
		t.Fatalf("meta 应返回 200，实际 %d", status)
	}

	data, _ := response["data"].(map[string]any)
	if data["protocol"] != cncp.Protocol {
		t.Errorf("protocol 应为 %q，实际 %v", cncp.Protocol, data["protocol"])
	}

	features, _ := data["features"].(map[string]any)
	if features["configEncryption"] != cncpcrypto.AlgName {
		t.Errorf("configEncryption 应为 %q，实际 %v", cncpcrypto.AlgName, features["configEncryption"])
	}

	// 响应里绝不能出现节点信息或密钥。
	//
	// ⚠️ 断言要**精确**。第一版这里搜的是"密码"与"password"，
	// 结果命中了安全公告里的"密码学意义上的绝对保密" —— 那是正常的说明文字。
	// 过宽的断言会让测试变成"狼来了"：真正的问题出现时，
	// 已经没人认真看这条失败了。所以按**具体值**搜，不按词搜。
	raw, _ := json.Marshal(response)
	for _, forbidden := range []string{
		"hk1.example.com", "hk2.example.com", // 上游节点域名
		"up.example.com",        // 上游订阅地址
		"g_testgrant",           // 套餐 id（属于用户私有数据）
		"tester@example.com",    // 用户账号
		"app_key", "master.key", // 服务端密钥
		"3547572381", // 用户 QQ
	} {
		if strings.Contains(string(raw), forbidden) {
			t.Errorf("meta 响应里不该出现 %q：%s", forbidden, raw)
		}
	}
}

// TestMetaKeepsLegacyFlatFields 锁住 meta 的"只增不减"契约。
//
// ===========================================================================
// 为什么这条测试必须存在
// ===========================================================================
// 已经装在用户机器上的 Windows / 安卓客户端读的是**顶层**字段：
//
//	meta.qqNumber / meta.qqGroup / meta.purchaseHint / meta.serverTime
//	meta.features.selfRegistration / requiresQq / deviceRegistration ...
//
// 新架构把这些内容挪进了 `contact` 嵌套对象并重命名了功能标志 ——
// 于是老客户端读到的全是空值：界面上没有站长 QQ 号、没有联系提示，
// "注册账号"按钮因为 `selfRegistration=false` 而消失。
//
// 这类回归**不会报错**，只会让界面少几块内容，所以只能靠测试守住。
func TestMetaKeepsLegacyFlatFields(t *testing.T) {
	env := setupEnv(t)

	// 站长的联系方式必须是服务端配置下发的，客户端不硬编码。
	for key, value := range map[string]string{
		"contact_qq":       "3547572381",
		"contact_qq_group": "123456789",
		"purchase_hint":    "联系站长购买",
	} {
		if err := env.data.SetSetting(key, value, "public"); err != nil {
			t.Fatalf("写入设置 %s 失败：%v", key, err)
		}
	}

	status, response := env.call(t, http.MethodGet, "/api/v1/meta", nil, "")
	if status != http.StatusOK {
		t.Fatalf("meta 应返回 200，实际 %d", status)
	}

	data, _ := response["data"].(map[string]any)

	// ---- 扁平字段（老客户端在读）----
	for key, want := range map[string]string{
		"qqNumber":     "3547572381",
		"qqGroup":      "123456789",
		"purchaseHint": "联系站长购买",
		"registerUrl":  "https://panel.example.com/register",
	} {
		if got, _ := data[key].(string); got != want {
			t.Errorf("meta.%s 应为 %q，实际 %q", key, want, got)
		}
	}

	if serverTime, _ := data["serverTime"].(float64); serverTime <= 0 {
		t.Errorf("meta.serverTime 应为正数时间戳，实际 %v", data["serverTime"])
	}
	if installed, _ := data["installed"].(bool); !installed {
		t.Error("meta.installed 应为 true")
	}
	if brand, _ := data["brand"].(string); brand == "" {
		t.Error("meta.brand 不应为空")
	}

	// ---- 嵌套对象（新客户端在读）----
	contact, _ := data["contact"].(map[string]any)
	if contact["qq"] != "3547572381" || contact["qqGroup"] != "123456789" {
		t.Errorf("contact 里的联系方式不对：%v", contact)
	}

	// ---- 功能标志 ----
	features, _ := data["features"].(map[string]any)
	for _, key := range []string{
		"deviceRegistration", "requiresDeviceActivation", "selfRegistration",
		"requiresQq", "requiresPlanGrant", "autoActivateAccount",
		"nodeSelection", "modeSelection", "errorReport", "deviceSelfService",
	} {
		if value, ok := features[key].(bool); !ok || !value {
			t.Errorf("features.%s 应为 true，实际 %v", key, features[key])
		}
	}

	if features["configEncryption"] != cncpcrypto.AlgName {
		t.Errorf("configEncryption 应为 %q，实际 %v", cncpcrypto.AlgName, features["configEncryption"])
	}

	formats, _ := features["configFormats"].([]any)
	if len(formats) != 2 {
		t.Errorf("configFormats 应有两项，实际 %v", features["configFormats"])
	}
}

// TestMetaSplitsDownloadURLByPlatform 验证下载地址按平台分开下发。
//
// 为什么值得单独钉：Windows 包和安卓包**完全不通用**。只下发一个地址的话，
// 手机用户点「去下载」会下到一个 exe —— 这个错误只有用户会撞上，
// 站长拿自己的 Windows 电脑测一百遍也测不出来。
func TestMetaSplitsDownloadURLByPlatform(t *testing.T) {
	// ⚠️ 每个子测试**各自**开一个 env。
	// 共用一个的话，前一个子测试写进库里的设置会漏到后一个里 ——
	// 第一版就是这样，结果"都没配"那一项读到的全是上一个子测试的地址。
	open := func(t *testing.T) *testEnv {
		t.Helper()

		return setupEnv(t)
	}

	set := func(t *testing.T, env *testEnv, key, value string) {
		t.Helper()

		if err := env.data.SetSetting(key, value, "public"); err != nil {
			t.Fatalf("写入设置 %s 失败：%v", key, err)
		}
	}

	read := func(t *testing.T, env *testEnv) map[string]any {
		t.Helper()

		status, response := env.call(t, http.MethodGet, "/api/v1/meta", nil, "")
		if status != http.StatusOK {
			t.Fatalf("meta 应返回 200，实际 %d", status)
		}

		data, _ := response["data"].(map[string]any)

		return data
	}

	t.Run("两个平台各下发各的", func(t *testing.T) {
		env := open(t)
		set(t, env, "windows_download_url", "https://dl.example.com/ClashClient-Setup.exe")
		set(t, env, "android_download_url", "https://dl.example.com/app-release.apk")

		data := read(t, env)

		if got, _ := data["windowsDownloadUrl"].(string); got != "https://dl.example.com/ClashClient-Setup.exe" {
			t.Errorf("windowsDownloadUrl 不对：%q", got)
		}
		if got, _ := data["androidDownloadUrl"].(string); got != "https://dl.example.com/app-release.apk" {
			t.Errorf("androidDownloadUrl 不对：%q", got)
		}
	})

	t.Run("旧的 downloadUrl 跟着 Windows 走", func(t *testing.T) {
		env := open(t)
		set(t, env, "windows_download_url", "https://dl.example.com/setup.exe")

		// 老客户端（只认 downloadUrl）全都是 Windows 版。
		// 给它们安卓的 apk 地址等于什么都没给。
		if got, _ := read(t, env)["downloadUrl"].(string); got != "https://dl.example.com/setup.exe" {
			t.Errorf("downloadUrl 应当跟着 Windows 地址，实际 %q", got)
		}
	})

	t.Run("拆分前的旧设置仍然生效", func(t *testing.T) {
		env := open(t)
		set(t, env, "client_download_url", "https://old.example.com/ClashClient.zip")

		data := read(t, env)

		if got, _ := data["windowsDownloadUrl"].(string); got != "https://old.example.com/ClashClient.zip" {
			t.Errorf("旧的 client_download_url 应当仍然生效，实际 %q", got)
		}
		// 安卓那条绝不能跟着回退：那是 Windows 包。
		if got, _ := data["androidDownloadUrl"].(string); got != "" {
			t.Errorf("安卓地址不该回退到旧的 Windows 地址，实际 %q", got)
		}
	})

	t.Run("都没配就是空串，不能是 null", func(t *testing.T) {
		env := open(t)

		data := read(t, env)

		// 客户端做的是 `.Trim()` / `.isNotEmpty()`，null 会让它崩或者一直显示提示条。
		for _, key := range []string{"downloadUrl", "windowsDownloadUrl", "androidDownloadUrl"} {
			value, ok := data[key].(string)
			if !ok {
				t.Errorf("meta.%s 应当是字符串（空串），实际 %T = %v", key, data[key], data[key])

				continue
			}
			if value != "" {
				t.Errorf("没配时 meta.%s 应当是空串，实际 %q", key, value)
			}
		}
	})
}

// TestMetaSplitsVersionByPlatform 验证版本号按平台分开下发。
//
// 为什么值得单独钉：两端各自发版，版本号对不齐是常态（Windows 发 1.2.11 时
// 安卓可能还在 1.2.9）。共用一个 latestVersion 只有两种结果 ——
// 按高的填，安卓用户被反复提示更新、点完还是同一个包（更新循环）；
// 按低的填，Windows 用户永远收不到提示。
func TestMetaSplitsVersionByPlatform(t *testing.T) {
	// 每个子测试各自开 env：共用一个的话前一个写的设置会漏到后一个，
	// 这是这个包里已经踩过一次的坑。
	read := func(t *testing.T, settings map[string]string) map[string]any {
		t.Helper()

		env := setupEnv(t)
		for key, value := range settings {
			if err := env.data.SetSetting(key, value, "public"); err != nil {
				t.Fatalf("写入设置 %s 失败：%v", key, err)
			}
		}

		status, response := env.call(t, http.MethodGet, "/api/v1/meta", nil, "")
		if status != http.StatusOK {
			t.Fatalf("meta 应返回 200，实际 %d", status)
		}

		data, _ := response["data"].(map[string]any)

		return data
	}

	str := func(data map[string]any, key string) string {
		value, _ := data[key].(string)

		return value
	}

	t.Run("安卓没配时继承 Windows", func(t *testing.T) {
		data := read(t, map[string]string{
			"latest_client_version": "1.2.11",
			"min_client_version":    "1.1.0",
		})

		if got := str(data, "latestVersion"); got != "1.2.11" {
			t.Errorf("latestVersion（Windows）应为 1.2.11，实际 %q", got)
		}
		if got := str(data, "androidLatestVersion"); got != "1.2.11" {
			t.Errorf("安卓没配时应当继承 Windows 的 1.2.11，实际 %q", got)
		}
		if got := str(data, "androidMinClient"); got != "1.1.0" {
			t.Errorf("androidMinClient 应当继承 1.1.0，实际 %q", got)
		}
	})

	t.Run("两端各配各的，互不影响", func(t *testing.T) {
		data := read(t, map[string]string{
			"latest_client_version":         "1.2.11",
			"android_latest_client_version": "1.2.9",
		})

		if got := str(data, "latestVersion"); got != "1.2.11" {
			t.Errorf("Windows 应为 1.2.11，实际 %q", got)
		}
		if got := str(data, "androidLatestVersion"); got != "1.2.9" {
			t.Errorf("安卓应为 1.2.9，实际 %q —— 配了安卓专用值就不能再继承 Windows", got)
		}
	})

	t.Run("都没配就是空串，不能是 null", func(t *testing.T) {
		data := read(t, nil)

		for _, key := range []string{"latestVersion", "androidLatestVersion", "androidMinClient"} {
			if _, ok := data[key].(string); !ok {
				t.Errorf("meta.%s 应当是字符串（空串），实际 %T = %v", key, data[key], data[key])
			}
		}
	})

	t.Run("强制更新：安卓没配就继承 Windows", func(t *testing.T) {
		data := read(t, map[string]string{"force_client_update": "1"})

		if force, _ := data["forceUpdate"].(bool); !force {
			t.Error("Windows 的 forceUpdate 应为 true")
		}
		if force, _ := data["androidForceUpdate"].(bool); !force {
			t.Error("安卓没配强制更新时应当继承 Windows 的 true")
		}
	})

	t.Run("强制更新：安卓明确填 0 就关掉，不继承 Windows", func(t *testing.T) {
		// 这一条是"留空 = 继承"和"填 0 = 关闭"必须能区分开。
		// 用 settingBool(key, windowsForce) 的写法会把两者混为一谈 ——
		// 站长明明把安卓的强制更新关掉了却还在强推，说不通。
		data := read(t, map[string]string{
			"force_client_update":         "1",
			"android_force_client_update": "0",
		})

		if force, _ := data["forceUpdate"].(bool); !force {
			t.Error("Windows 的 forceUpdate 应为 true")
		}
		if force, _ := data["androidForceUpdate"].(bool); force {
			t.Error("安卓明确填了 0，就不该再继承 Windows 的 true")
		}
	})
}

// TestMetaDelayTestSettings 验证节点测速地址与超时按服务端配置下发。
//
// 为什么值得钉：
//
//	测速请求是**穿过节点**发出去的，默认地址（gstatic）在某些线路上根本不通。
//	那种情况下用户看到的是「所有节点都超时」，会以为功能坏了 ——
//	而真正的原因只是一个选错的测速地址。写死在客户端里的话，
//	站长只能重新编译两个客户端才能修；所以这项必须走服务端配置。
func TestMetaDelayTestSettings(t *testing.T) {
	read := func(t *testing.T, settings map[string]string) map[string]any {
		t.Helper()

		env := setupEnv(t)
		for key, value := range settings {
			if err := env.data.SetSetting(key, value, "public"); err != nil {
				t.Fatalf("写入设置 %s 失败：%v", key, err)
			}
		}

		status, response := env.call(t, http.MethodGet, "/api/v1/meta", nil, "")
		if status != http.StatusOK {
			t.Fatalf("meta 应返回 200，实际 %d", status)
		}

		data, _ := response["data"].(map[string]any)

		return data
	}

	t.Run("没配时给默认值，不能是空串", func(t *testing.T) {
		// 空串会让客户端拼出 `url=&timeout=`，虽然内核会退回自己的默认值，
		// 但客户端就没法在界面上说明"测的是哪个地址"了。
		data := read(t, nil)

		if got, _ := data["delayTestUrl"].(string); got != cncp.DefaultDelayTestURL {
			t.Errorf("没配时 delayTestUrl 应为 %q，实际 %q", cncp.DefaultDelayTestURL, got)
		}
		if got, _ := data["delayTestTimeoutMs"].(float64); int(got) != cncp.DefaultDelayTestTimeoutMS {
			t.Errorf("没配时 delayTestTimeoutMs 应为 %d，实际 %v", cncp.DefaultDelayTestTimeoutMS, data["delayTestTimeoutMs"])
		}
	})

	t.Run("配了就用自己的值", func(t *testing.T) {
		data := read(t, map[string]string{
			"delay_test_url":        "http://www.baidu.com",
			"delay_test_timeout_ms": "3000",
		})

		if got, _ := data["delayTestUrl"].(string); got != "http://www.baidu.com" {
			t.Errorf("delayTestUrl 应为 http://www.baidu.com，实际 %q", got)
		}
		if got, _ := data["delayTestTimeoutMs"].(float64); int(got) != 3000 {
			t.Errorf("delayTestTimeoutMs 应为 3000，实际 %v", data["delayTestTimeoutMs"])
		}
	})

	t.Run("超时值非法时退回默认，不能让 meta 失败", func(t *testing.T) {
		// 这是纯展示参数，为一个填错的数字让整个 meta 接口 500 是不划算的：
		// 客户端拿不到 meta 就完全没法用。
		for _, bad := range []string{"abc", "0", "-5", ""} {
			data := read(t, map[string]string{"delay_test_timeout_ms": bad})

			got, ok := data["delayTestTimeoutMs"].(float64)
			if !ok {
				t.Fatalf("delay_test_timeout_ms=%q 时 meta 应当正常返回，实际 %v", bad, data)
			}
			if int(got) != cncp.DefaultDelayTestTimeoutMS {
				t.Errorf("delay_test_timeout_ms=%q 应退回默认 %d，实际 %v",
					bad, cncp.DefaultDelayTestTimeoutMS, got)
			}
		}
	})

	t.Run("超时值被夹在 1000～60000 之间", func(t *testing.T) {
		// 太小会让正常节点全部判超时；太大用户点一次测速要干等。
		cases := map[string]int{
			"1":     1000,
			"999":   1000,
			"1000":  1000,
			"60000": 60000,
			"99999": 60000,
		}

		for raw, want := range cases {
			data := read(t, map[string]string{"delay_test_timeout_ms": raw})

			if got, _ := data["delayTestTimeoutMs"].(float64); int(got) != want {
				t.Errorf("delay_test_timeout_ms=%s 应夹到 %d，实际 %v", raw, want, got)
			}
		}
	})
}

// TestMetaReflectsRegistrationSwitch 验证关掉注册后，老客户端会收起注册入口。
func TestMetaReflectsRegistrationSwitch(t *testing.T) {
	env := setupEnv(t)

	if err := env.data.SetSetting("allow_registration", "0", "public"); err != nil {
		t.Fatalf("写入设置失败：%v", err)
	}

	_, response := env.call(t, http.MethodGet, "/api/v1/meta", nil, "")
	data, _ := response["data"].(map[string]any)
	features, _ := data["features"].(map[string]any)

	if features["selfRegistration"] != false {
		t.Errorf("关掉 allow_registration 后 selfRegistration 应为 false，实际 %v",
			features["selfRegistration"])
	}
}

// TestDeviceStatusReadback 覆盖 `GET /api/v1/devices/{deviceId}`。
//
// 这是 Windows 客户端**每次启动都会调**的接口（用来把"设备未注册"
// 这类错误在登录之前拦下来）。新服务端漏了它 —— 客户端拿到 404 后
// 只能显示一句笼统的"服务不可用"。
func TestDeviceStatusReadback(t *testing.T) {
	env := setupEnv(t)

	// ---- 未注册的设备：找到与否是数据，不是错误 ----
	unknown := "d_" + hex.EncodeToString(randomBytes(t, 16))
	status, response := env.call(t, http.MethodGet, "/api/v1/devices/"+unknown, nil, "")
	if status != http.StatusOK {
		t.Fatalf("查询未注册设备应返回 200，实际 %d：%v", status, response)
	}

	data, _ := response["data"].(map[string]any)
	if data["found"] != false {
		t.Errorf("未注册设备 found 应为 false，实际 %v", data["found"])
	}
	if data["status"] != "unknown" {
		t.Errorf("未注册设备 status 应为 unknown，实际 %v", data["status"])
	}
	if data["deviceId"] != unknown {
		t.Errorf("deviceId 应被回显，实际 %v", data["deviceId"])
	}

	// ---- deviceId 格式错误：400 ----
	status, response = env.call(t, http.MethodGet, "/api/v1/devices/not-a-device", nil, "")
	if status != http.StatusBadRequest {
		t.Errorf("非法 deviceId 应返回 400，实际 %d：%v", status, response)
	}

	// ---- 注册后回读 ----
	// 登录只是为了验证 hasAccount 变化，令牌本身用不上。
	env.registerAndLogin(t)

	status, response = env.call(t, http.MethodGet, "/api/v1/devices/"+env.deviceID, nil, "")
	if status != http.StatusOK {
		t.Fatalf("查询已注册设备应返回 200，实际 %d：%v", status, response)
	}

	data, _ = response["data"].(map[string]any)
	if data["found"] != true {
		t.Fatalf("已注册设备 found 应为 true，实际 %v", data["found"])
	}
	if data["hasAccount"] != true {
		t.Errorf("登录后设备应已归属账号，实际 hasAccount=%v", data["hasAccount"])
	}
	if data["status"] != "pending" && data["status"] != "active" {
		t.Errorf("设备状态取值异常：%v", data["status"])
	}

	// 这个接口**无鉴权**，所以绝不能回任何可用于关联或伪造的信息。
	raw, _ := json.Marshal(response)
	for _, forbidden := range []string{
		"tester@example.com", // 账号
		"3547572381",         // QQ
		"publicKey", "keyId", // 公钥材料
		"g_testgrant",     // 套餐
		"hk1.example.com", // 节点
	} {
		if strings.Contains(string(raw), forbidden) {
			t.Errorf("device 状态响应里不该出现 %q：%s", forbidden, raw)
		}
	}

	// ---- 方法不对：405 而不是 404 ----
	status, _ = env.call(t, http.MethodPost, "/api/v1/devices/"+env.deviceID, map[string]any{}, "")
	if status != http.StatusMethodNotAllowed {
		t.Errorf("POST 设备状态应返回 405，实际 %d", status)
	}
}

// TestAuthRegisterEndpointAndFullFlow 覆盖 `POST /api/v1/auth/register`。
//
// 走完"注册 → 登录 → 没有套餐 → 站长分配 → 取配置"的完整路径，
// 证明自助注册出来的账号确实是"能用但没资源"，而不是"注册了也没用"。
func TestAuthRegisterEndpointAndFullFlow(t *testing.T) {
	env := setupEnv(t)

	// 注册接口本身**不需要设备**，但注册完要登录就必须先有设备 ——
	// 与真实客户端一致（客户端启动时先注册设备，用户再去注册账号）。
	env.registerDevice(t)

	payload := map[string]any{
		"email":    "newbie@example.com",
		"password": "NewbiePassword123",
		"qq":       "123456789",
		"name":     "新用户",
	}

	status, response := env.call(t, http.MethodPost, "/api/v1/auth/register", payload, "")
	if status != http.StatusCreated {
		t.Fatalf("注册应返回 201，实际 %d：%v", status, response)
	}

	data, _ := response["data"].(map[string]any)

	// 字段名是既有客户端的契约
	for key, want := range map[string]string{
		"accountId": "newbie@example.com",
		"email":     "newbie@example.com",
		"qq":        "123456789",
		"status":    "active",
	} {
		if got, _ := data[key].(string); got != want {
			t.Errorf("注册响应 %s 应为 %q，实际 %q", key, want, got)
		}
	}

	if message, _ := data["message"].(string); message == "" {
		t.Error("注册响应必须带一句给用户看的 message")
	}
	if serverTime, _ := data["serverTime"].(float64); serverTime <= 0 {
		t.Errorf("注册响应缺少 serverTime：%v", data["serverTime"])
	}
	// 新注册账号**没有任何套餐**，这个前提不能破。
	if plans, ok := data["plans"].([]any); !ok || len(plans) != 0 {
		t.Errorf("新注册账号不该有套餐，实际 %v", data["plans"])
	}

	// ---- 重复注册被拒 ----
	status, response = env.call(t, http.MethodPost, "/api/v1/auth/register", payload, "")
	if status != http.StatusBadRequest {
		t.Errorf("重复邮箱应返回 400，实际 %d：%v", status, response)
	}
	assertErrorCode(t, response, cncp.CodeInvalidRequest)

	// ---- 重复 QQ 被拒（换成另一个邮箱）----
	status, response = env.call(t, http.MethodPost, "/api/v1/auth/register", map[string]any{
		"email": "other@example.com", "password": "AnotherPassword123", "qq": "123456789",
	}, "")
	if status != http.StatusBadRequest {
		t.Errorf("重复 QQ 应返回 400，实际 %d：%v", status, response)
	}

	// ---- 缺少 QQ 被拒（QQ 是必填的）----
	status, _ = env.call(t, http.MethodPost, "/api/v1/auth/register", map[string]any{
		"email": "noqq@example.com", "password": "AnotherPassword123",
	}, "")
	if status != http.StatusBadRequest {
		t.Errorf("缺 QQ 应返回 400，实际 %d", status)
	}

	// ---- 短口令被拒 ----
	status, _ = env.call(t, http.MethodPost, "/api/v1/auth/register", map[string]any{
		"email": "short@example.com", "password": "123", "qq": "987654321",
	}, "")
	if status != http.StatusBadRequest {
		t.Errorf("短口令应返回 400，实际 %d", status)
	}

	// ---- 数字账号不给注册（历史账号形态，不能成为新入口）----
	status, _ = env.call(t, http.MethodPost, "/api/v1/auth/register", map[string]any{
		"email": "12345678", "password": "AnotherPassword123", "qq": "111222333",
	}, "")
	if status != http.StatusBadRequest {
		t.Errorf("数字账号应返回 400，实际 %d", status)
	}

	// ---- 注册出来的账号能登录 ----
	status, response = env.call(t, http.MethodPost, "/api/v1/auth/login", map[string]any{
		"email": "newbie@example.com", "password": "NewbiePassword123", "deviceId": env.deviceID,
	}, "")
	if status != http.StatusOK {
		t.Fatalf("新账号登录应返回 200，实际 %d：%v", status, response)
	}

	loginData, _ := response["data"].(map[string]any)
	newToken, _ := loginData["token"].(string)
	if newToken == "" {
		t.Fatalf("登录响应里没有 token：%v", response)
	}

	// ---- 取配置必须先被 scheme 校验拦住：planId 是必填参数 ----
	//
	// 顺序与现有实现一致：`planId` 缺失是 invalid_request，
	// 而不是含糊的"没有套餐"。客户端本来就该从 account 视图里取 id 再传回来。
	status, response = env.call(t, http.MethodPost, "/api/v1/config", map[string]any{
		"deviceId": env.deviceID,
		"nonce":    hex.EncodeToString(randomBytes(t, 16)),
		"ts":       time.Now().Unix(),
	}, newToken)
	if status != http.StatusBadRequest {
		t.Errorf("缺 planId 应返回 400，实际 %d：%v", status, response)
	}
	assertErrorCode(t, response, cncp.CodeInvalidRequest)

	// ---- 传了 planId 但这个账号一个套餐都没有 → no_plan ----
	//
	// 这个区分很重要：`not_found` 会让用户以为"我的套餐没了"，
	// 而 `no_plan` 对应的是"还没给你开通，去联系站长"。
	status, response = env.call(t, http.MethodPost, "/api/v1/config", map[string]any{
		"deviceId": env.deviceID,
		"planId":   "g_notgrantedyet",
		"nonce":    hex.EncodeToString(randomBytes(t, 16)),
		"ts":       time.Now().Unix(),
	}, newToken)
	if status == http.StatusOK {
		t.Fatal("没有套餐的账号不该能取到配置")
	}
	assertErrorCode(t, response, cncp.CodeNoPlan)

	// ---- 站长分配套餐后就能取配置了 ----
	upstreamID := int64(1)
	if err := env.data.InsertAccountPlan(store.AccountPlan{
		AccountID:        "newbie@example.com",
		GrantID:          "g_newbiegrant001",
		Title:            "新用户套餐",
		PlanName:         "test",
		ServiceStatus:    "normal",
		ExpiresAt:        time.Now().Add(30 * 24 * time.Hour).Unix(),
		DeviceLimit:      2,
		RewriteProfileID: nil,
		UpstreamID:       &upstreamID,
	}); err != nil {
		t.Fatalf("分配套餐失败：%v", err)
	}

	envelope := env.fetchConfig(t, newToken, map[string]any{
		"deviceId": env.deviceID,
		"planId":   "g_newbiegrant001",
		"nonce":    hex.EncodeToString(randomBytes(t, 16)),
		"ts":       time.Now().Unix(),
	})

	// 用**这台设备的私钥**解开 —— 证明注册出来的账号走完了整条链路。
	if body := env.decryptConfig(t, envelope); !strings.Contains(body, "香港 01") {
		t.Errorf("配置内容不对：%s", truncate(body, 200))
	}
}

// TestRegisterRateLimitIsShared 验证注册限速与网页端共用同一个计数器。
func TestRegisterRateLimitIsShared(t *testing.T) {
	env := setupEnv(t)

	// 限速是 5 次/小时/IP。测试环境下所有请求的 IP 都一样。
	for i := 0; i < 5; i++ {
		status, response := env.call(t, http.MethodPost, "/api/v1/auth/register", map[string]any{
			"email":    fmt.Sprintf("bulk%d@example.com", i),
			"password": "BulkPassword123",
			"qq":       fmt.Sprintf("90000000%d", i),
		}, "")
		if status != http.StatusCreated {
			t.Fatalf("第 %d 次注册应成功，实际 %d：%v", i+1, status, response)
		}
	}

	status, response := env.call(t, http.MethodPost, "/api/v1/auth/register", map[string]any{
		"email": "overflow@example.com", "password": "BulkPassword123", "qq": "999999999",
	}, "")
	if status != http.StatusTooManyRequests {
		t.Fatalf("超限注册应返回 429，实际 %d：%v", status, response)
	}
	assertErrorCode(t, response, cncp.CodeRateLimited)
}

// TestRegisterDisabledHonoursSetting 验证关掉注册后接口真的拒绝。
func TestRegisterDisabledHonoursSetting(t *testing.T) {
	env := setupEnv(t)

	if err := env.data.SetSetting("allow_registration", "false", "public"); err != nil {
		t.Fatalf("写入设置失败：%v", err)
	}

	status, response := env.call(t, http.MethodPost, "/api/v1/auth/register", map[string]any{
		"email": "blocked@example.com", "password": "BlockedPassword123", "qq": "555666777",
	}, "")
	if status == http.StatusCreated {
		t.Fatalf("关掉注册后不该注册成功：%v", response)
	}
	assertErrorCode(t, response, cncp.CodeRegistrationDisabled)
}

// TestPlanUsageIsNotTheWholeLine 守住"用量要减基线"。
//
// ===========================================================================
// 这条测试是在线上真机验证时逼出来的
// ===========================================================================
// 上游的 `subscription-userinfo` 报的是**整条线路**的累计用量 ——
// 那家机场的所有用户共享同一个数字（实测 66 GB）。
//
// 第一版把它直接当成"这位用户用了多少"写进 `account_plans.last_used_bytes`。
// 后果：一条 1 GB 的试用套餐**第一次取配置就显示已用 66 GB**，
// 第二次请求直接被判定超额（403 quota_exceeded）；
// 而 250 GB 的套餐会被别人的流量挤爆。
//
// 上游桩报的是 upload=1000; download=2000（合计 3000）。
// 所以"用户的已用量"必须是 0（首次观测建立基线），而不是 3000。
func TestPlanUsageIsNotTheWholeLine(t *testing.T) {
	env := setupEnv(t)
	token := env.registerAndLogin(t)

	// 取两次配置：第一次建立基线，第二次才会体现出"已用量"。
	for attempt := 1; attempt <= 2; attempt++ {
		status, response := env.call(t, http.MethodPost, "/api/v1/config", map[string]any{
			"deviceId": env.deviceID,
			"planId":   env.grantID,
			"nonce":    hex.EncodeToString(randomBytes(t, 16)),
			"ts":       time.Now().Unix(),
		}, token)
		if status != http.StatusOK {
			t.Fatalf("第 %d 次取配置应 200，实际 %d：%v", attempt, status, response)
		}
	}

	// 套餐的已用量必须是"这条套餐自己用的"，不是整条线路的累计值 3000。
	var used int64
	if err := env.data.DB().QueryRow(
		`SELECT last_used_bytes FROM account_plans WHERE grant_id = ?`, env.grantID,
	).Scan(&used); err != nil {
		t.Fatalf("读取套餐用量失败：%v", err)
	}

	if used >= 3000 {
		t.Errorf("套餐已用量是 %d —— 那是整条线路的累计值，不是这位用户的用量"+
			"（上游桩报的合计就是 3000）", used)
	}
	if used != 0 {
		t.Errorf("首次观测后这位用户的已用量应为 0（基线刚建立），实际 %d", used)
	}

	// 基线必须真的被记下来了 —— 否则下次观测又会把它当成本人用量。
	usage, err := env.data.LinkUsageFor("grant:" + env.grantID)
	if err != nil {
		t.Fatalf("应记下套餐的用量基线：%v", err)
	}
	if usage.BaselineBytes != 3000 {
		t.Errorf("基线应记成上游当前累计值 3000，实际 %d", usage.BaselineBytes)
	}
}

// TestPlanUsageDoesNotCutOffUsersForOthersTraffic 验证"别人用的流量不会把这位用户挤爆"。
func TestPlanUsageDoesNotCutOffUsersForOthersTraffic(t *testing.T) {
	env := setupEnv(t)
	token := env.registerAndLogin(t)

	// 一条只有 100 字节额度的套餐 —— 比上游报的 3000 小得多。
	if _, err := env.data.DB().Exec(
		`UPDATE account_plans SET traffic_limit_bytes = 100 WHERE grant_id = ?`,
		env.grantID); err != nil {
		t.Fatalf("改套餐失败：%v", err)
	}

	// 连续取三次，每次都必须成功：
	// 如果拿整条线路的累计值当本人用量，第一次之后就会被判超额。
	for attempt := 1; attempt <= 3; attempt++ {
		status, response := env.call(t, http.MethodPost, "/api/v1/config", map[string]any{
			"deviceId": env.deviceID,
			"planId":   env.grantID,
			"nonce":    hex.EncodeToString(randomBytes(t, 16)),
			"ts":       time.Now().Unix(),
		}, token)
		if status != http.StatusOK {
			t.Fatalf("第 %d 次取配置应 200（本人没用流量，不该被别人的用量挤爆），实际 %d：%v",
				attempt, status, response)
		}
	}
}

func TestFullClientFlow(t *testing.T) {
	env := setupEnv(t)
	token := env.registerAndLogin(t)

	// ---- account ----
	status, response := env.call(t, http.MethodGet, "/api/v1/account", nil, token)
	if status != http.StatusOK {
		t.Fatalf("account 应返回 200，实际 %d：%v", status, response)
	}

	data, _ := response["data"].(map[string]any)
	if data["email"] != env.accountID {
		t.Errorf("account 应回显邮箱，实际 %v", data["email"])
	}

	device, _ := data["device"].(map[string]any)
	if device["status"] != "active" {
		t.Errorf("设备应已被自动激活，实际 %v", device["status"])
	}

	plans, _ := data["plans"].([]any)
	if len(plans) != 1 {
		t.Fatalf("应有 1 条套餐，实际 %d", len(plans))
	}

	plan, _ := plans[0].(map[string]any)
	if plan["canConnect"] != true {
		t.Errorf("套餐应可连接，实际 canConnect=%v denyReason=%v", plan["canConnect"], plan["denyReason"])
	}
	if _, exists := plan["denyReason"]; !exists {
		t.Error("denyReason 字段必须始终存在（客户端用字段存在性判断）")
	}

	// ---- 老客户端在读的字段一个都不能少 ----
	//
	// Windows 客户端的 `AccountInfo` 直接绑这些名字：少了 `activeDevices`
	// 它会显示"0 台设备"，少了 `device.activatedAt` 会显示空白的激活时间。
	if activeDevices, ok := data["activeDevices"].(float64); !ok || activeDevices < 1 {
		t.Errorf("account.activeDevices 应至少为 1，实际 %v", data["activeDevices"])
	}
	if serverTime, ok := data["serverTime"].(float64); !ok || serverTime <= 0 {
		t.Errorf("account.serverTime 应为正数时间戳，实际 %v", data["serverTime"])
	}
	if _, exists := data["notice"]; !exists {
		t.Error("account.notice 字段必须存在（客户端用它显示站长提示）")
	}
	if _, exists := device["activatedAt"]; !exists {
		t.Error("account.device.activatedAt 字段必须存在（可以是 null）")
	}
	// 注册时间：客户端「我的」页要显示它（以前只能从套餐到期时间倒推，那是错的）。
	if createdAt, ok := data["createdAt"].(float64); !ok || createdAt <= 0 {
		t.Errorf("account.createdAt 应为正数时间戳（注册时间），实际 %v", data["createdAt"])
	}
	if device["deviceId"] != env.deviceID {
		t.Errorf("account.device.deviceId 应是当前设备，实际 %v", device["deviceId"])
	}
	if device["isCurrent"] != true {
		t.Errorf("account.device.isCurrent 应为 true，实际 %v", device["isCurrent"])
	}

	// account 响应里绝不能有**节点**信息。
	//
	// 同样按具体值搜而不是按词搜：第一版搜的是 "example.com"，
	// 结果命中了用户自己的邮箱 tester@example.com —— 那是必须回显的字段。
	raw, _ := json.Marshal(response)
	for _, forbidden := range []string{
		"hk1.example.com", "hk2.example.com", "exp.example.com", // 节点服务器
		"up.example.com",                               // 上游订阅地址
		"aes-256-gcm", "cipher", "password", "proxies", // 节点凭据与配置片段
	} {
		if strings.Contains(string(raw), forbidden) {
			t.Errorf("account 响应里不该出现 %q：%s", forbidden, raw)
		}
	}

	// ---- config ----
	configResponse := env.fetchConfig(t, token, map[string]any{
		"deviceId": env.deviceID,
		"planId":   env.grantID,
		"nonce":    hex.EncodeToString(randomBytes(t, 16)),
		"ts":       time.Now().Unix(),
		"format":   "clash",
	})

	// 响应里不能有明文配置
	rawConfig, _ := json.Marshal(configResponse)
	for _, forbidden := range []string{"proxies:", "hk1.example.com", "server:"} {
		if strings.Contains(string(rawConfig), forbidden) {
			t.Errorf("config 响应里出现了明文片段 %q", forbidden)
		}
	}

	// ---- 信封里的元数据字段（老客户端在读）----
	for key, want := range map[string]any{
		"format": "clash",
		"alg":    cncpcrypto.AlgName,
		"info":   cncpcrypto.HKDFInfoConfig,
	} {
		if got := configResponse[key]; got != want {
			t.Errorf("config.%s 应为 %v，实际 %v", key, want, got)
		}
	}
	if serverTime, ok := configResponse["serverTime"].(float64); !ok || serverTime <= 0 {
		t.Errorf("config.serverTime 应为正数时间戳，实际 %v", configResponse["serverTime"])
	}
	if issuedAt, ok := configResponse["issuedAt"].(float64); !ok || issuedAt <= 0 {
		t.Errorf("config.issuedAt 应为正数时间戳，实际 %v", configResponse["issuedAt"])
	}
	if expiresAt, ok := configResponse["expiresAt"].(float64); !ok || expiresAt <= 0 {
		t.Errorf("config.expiresAt 应为正数时间戳，实际 %v", configResponse["expiresAt"])
	}

	// 用设备私钥解开
	plaintext := env.decryptConfig(t, configResponse)

	// 改写应已生效：含"过期"的节点被排除
	if strings.Contains(plaintext, "过期 剩余 1 天") {
		t.Error("被排除的节点仍然出现在配置里（改写未生效）")
	}
	if !strings.Contains(plaintext, "香港 01") {
		t.Error("正常节点不该被排除")
	}

	// 信息节点应已注入
	if !strings.Contains(plaintext, "剩余流量：") {
		t.Error("配置里缺少流量信息节点")
	}
	if !strings.Contains(plaintext, "套餐到期：") {
		t.Error("配置里缺少到期信息节点")
	}

	// proxyNames 应回给客户端
	names, _ := configResponse["proxyNames"].([]any)
	if len(names) == 0 {
		t.Fatal("响应里应带 proxyNames")
	}
	if names[0] != "剩余流量："+trafficSuffix(t, configResponse) {
		// 只检查前缀，具体流量数字由上游头决定
		if !strings.HasPrefix(names[0].(string), "剩余流量：") {
			t.Errorf("proxyNames 的第一个应先是信息节点，实际 %v", names[0])
		}
	}
}

func trafficSuffix(t *testing.T, response map[string]any) string {
	t.Helper()

	names, _ := response["proxyNames"].([]any)
	if len(names) == 0 {
		return ""
	}
	first, _ := names[0].(string)

	return strings.TrimPrefix(first, "剩余流量：")
}

// TestNodeSelectionApplies 验证节点选择真的改变了配置。
func TestNodeSelectionApplies(t *testing.T) {
	env := setupEnv(t)
	token := env.registerAndLogin(t)

	// 先取一次拿到节点列表
	first := env.fetchConfig(t, token, map[string]any{
		"deviceId": env.deviceID,
		"planId":   env.grantID,
		"nonce":    hex.EncodeToString(randomBytes(t, 16)),
		"ts":       time.Now().Unix(),
	})

	names, _ := first["proxyNames"].([]any)
	var target string
	for _, name := range names {
		if candidate, ok := name.(string); ok && strings.Contains(candidate, "香港 02") {
			target = candidate

			break
		}
	}
	if target == "" {
		t.Fatalf("找不到目标节点，可用节点：%v", names)
	}

	second := env.fetchConfig(t, token, map[string]any{
		"deviceId": env.deviceID,
		"planId":   env.grantID,
		"nonce":    hex.EncodeToString(randomBytes(t, 16)),
		"ts":       time.Now().Unix(),
		"node":     target,
		"mode":     "rule",
	})

	if second["appliedNode"] != target {
		t.Errorf("应回显生效的节点，want %q got %v", target, second["appliedNode"])
	}

	// 配置内容应变了（节点被提到首位 → configHash 变化）
	if second["configHash"] == first["configHash"] {
		t.Error("选了节点后 configHash 应当变化")
	}
}

// TestGlobalModeInsertsMatch 验证全局模式。
func TestGlobalModeInsertsMatch(t *testing.T) {
	env := setupEnv(t)
	token := env.registerAndLogin(t)

	response := env.fetchConfig(t, token, map[string]any{
		"deviceId": env.deviceID,
		"planId":   env.grantID,
		"nonce":    hex.EncodeToString(randomBytes(t, 16)),
		"ts":       time.Now().Unix(),
		"mode":     "global",
	})

	if response["appliedMode"] != "global" {
		t.Errorf("应回显 global，实际 %v", response["appliedMode"])
	}

	plaintext := env.decryptConfig(t, response)
	if !strings.Contains(plaintext, "MATCH,") {
		t.Error("全局模式应插入 MATCH 规则")
	}
}

// TestAuthFailures 覆盖各种鉴权失败。
func TestAuthFailures(t *testing.T) {
	env := setupEnv(t)

	t.Run("无令牌访问 account", func(t *testing.T) {
		status, response := env.call(t, http.MethodGet, "/api/v1/account", nil, "")
		if status != http.StatusUnauthorized {
			t.Errorf("应返回 401，实际 %d", status)
		}
		assertErrorCode(t, response, cncp.CodeUnauthorized)
	})

	t.Run("伪造令牌", func(t *testing.T) {
		status, response := env.call(t, http.MethodGet, "/api/v1/account", nil, strings.Repeat("a", 64))
		if status != http.StatusUnauthorized {
			t.Errorf("应返回 401，实际 %d", status)
		}
		assertErrorCode(t, response, cncp.CodeUnauthorized)
	})

	t.Run("错误密码与不存在的账号返回相同响应", func(t *testing.T) {
		// 注册一个设备才能测登录
		publicKey, _ := ecdh.X25519().NewPrivateKey(env.devicePriv)
		env.call(t, http.MethodPost, "/api/v1/devices/register", map[string]any{
			"deviceId":  env.deviceID,
			"keyId":     "k1_test",
			"publicKey": base64.StdEncoding.EncodeToString(publicKey.PublicKey().Bytes()),
			"platform":  "windows",
		}, "")

		statusA, responseA := env.call(t, http.MethodPost, "/api/v1/auth/login", map[string]any{
			"email": env.accountID, "password": "wrong-password", "deviceId": env.deviceID,
		}, "")
		statusB, responseB := env.call(t, http.MethodPost, "/api/v1/auth/login", map[string]any{
			"email": "nobody@example.com", "password": "wrong-password", "deviceId": env.deviceID,
		}, "")

		if statusA != statusB {
			t.Errorf("错误密码与不存在账号的状态码应相同：%d vs %d", statusA, statusB)
		}

		messageA := errorMessage(responseA)
		messageB := errorMessage(responseB)
		// 文案必须完全一致 —— 有差异就等于给了攻击者一个账号枚举接口
		if messageA != messageB {
			t.Errorf("文案应完全相同，否则可枚举账号\n  密码错: %q\n  不存在: %q", messageA, messageB)
		}
	})

	t.Run("未注册设备登录", func(t *testing.T) {
		status, response := env.call(t, http.MethodPost, "/api/v1/auth/login", map[string]any{
			"email":    env.accountID,
			"password": env.password,
			"deviceId": "d_" + hex.EncodeToString(randomBytes(t, 16)),
		}, "")
		if status != http.StatusForbidden {
			t.Errorf("应返回 403，实际 %d", status)
		}
		assertErrorCode(t, response, cncp.CodeDeviceNotActive)
	})
}

// TestConfigRejectsReplayAndSkew 覆盖防重放与时间戳校验。
func TestConfigRejectsReplayAndSkew(t *testing.T) {
	env := setupEnv(t)
	token := env.registerAndLogin(t)

	nonce := hex.EncodeToString(randomBytes(t, 16))

	// 第一次应当成功
	env.fetchConfig(t, token, map[string]any{
		"deviceId": env.deviceID,
		"planId":   env.grantID,
		"nonce":    nonce,
		"ts":       time.Now().Unix(),
	})

	// 同一个 nonce 再来一次 → 拒绝
	status, response := env.call(t, http.MethodPost, "/api/v1/config", map[string]any{
		"deviceId": env.deviceID,
		"planId":   env.grantID,
		"nonce":    nonce,
		"ts":       time.Now().Unix(),
	}, token)
	if status != http.StatusBadRequest {
		t.Errorf("重放应返回 400，实际 %d：%v", status, response)
	}
	assertErrorCode(t, response, cncp.CodeInvalidRequest)

	// 时间戳偏差过大 → 拒绝
	status, response = env.call(t, http.MethodPost, "/api/v1/config", map[string]any{
		"deviceId": env.deviceID,
		"planId":   env.grantID,
		"nonce":    hex.EncodeToString(randomBytes(t, 16)),
		"ts":       time.Now().Add(-10 * time.Minute).Unix(),
	}, token)
	if status != http.StatusBadRequest {
		t.Errorf("时间戳偏差过大应返回 400，实际 %d：%v", status, response)
	}
	assertErrorCode(t, response, cncp.CodeInvalidRequest)
}

// TestBlockedDeviceIsRejected 覆盖设备封禁。
func TestBlockedDeviceIsRejected(t *testing.T) {
	env := setupEnv(t)
	token := env.registerAndLogin(t)

	if err := env.data.SetDeviceStatus(env.deviceID, "blocked"); err != nil {
		t.Fatalf("封禁设备失败：%v", err)
	}

	status, response := env.call(t, http.MethodPost, "/api/v1/config", map[string]any{
		"deviceId": env.deviceID,
		"planId":   env.grantID,
		"nonce":    hex.EncodeToString(randomBytes(t, 16)),
		"ts":       time.Now().Unix(),
	}, token)
	if status != http.StatusForbidden {
		t.Errorf("被封禁设备取配置应返回 403，实际 %d：%v", status, response)
	}
	assertErrorCode(t, response, cncp.CodeDeviceNotActive)
}

// TestWrongDeviceIDRejected 覆盖"用 A 设备的令牌取 B 设备的配置"。
func TestWrongDeviceIDRejected(t *testing.T) {
	env := setupEnv(t)
	token := env.registerAndLogin(t)

	status, response := env.call(t, http.MethodPost, "/api/v1/config", map[string]any{
		"deviceId": "d_" + hex.EncodeToString(randomBytes(t, 16)),
		"planId":   env.grantID,
		"nonce":    hex.EncodeToString(randomBytes(t, 16)),
		"ts":       time.Now().Unix(),
	}, token)
	if status != http.StatusForbidden {
		t.Errorf("设备不一致应返回 403，实际 %d：%v", status, response)
	}
}

// TestUnknownPlanRejected 覆盖"请求别人的/不存在的套餐"。
func TestUnknownPlanRejected(t *testing.T) {
	env := setupEnv(t)
	token := env.registerAndLogin(t)

	status, response := env.call(t, http.MethodPost, "/api/v1/config", map[string]any{
		"deviceId": env.deviceID,
		"planId":   "g_doesnotexist9999",
		"nonce":    hex.EncodeToString(randomBytes(t, 16)),
		"ts":       time.Now().Unix(),
	}, token)
	if status != http.StatusNotFound {
		t.Errorf("不存在的套餐应返回 404，实际 %d：%v", status, response)
	}
	assertErrorCode(t, response, cncp.CodeNotFound)
}

// TestExpiredPlanRejected 覆盖套餐到期。
func TestExpiredPlanRejected(t *testing.T) {
	env := setupEnv(t)
	token := env.registerAndLogin(t)

	// 把套餐改成已过期
	if _, err := env.data.DB().Exec(
		`UPDATE account_plans SET expires_at = ? WHERE grant_id = ?`,
		time.Now().Add(-time.Hour).Unix(), env.grantID); err != nil {
		t.Fatalf("修改到期时间失败：%v", err)
	}

	// account 视图应标出 denyReason
	_, response := env.call(t, http.MethodGet, "/api/v1/account", nil, token)
	data, _ := response["data"].(map[string]any)
	plans, _ := data["plans"].([]any)
	plan, _ := plans[0].(map[string]any)

	if plan["denyReason"] != "expired" {
		t.Errorf("到期套餐的 denyReason 应为 expired，实际 %v", plan["denyReason"])
	}
	if plan["canConnect"] != false {
		t.Error("到期套餐不该可连接")
	}

	// 取配置应被拒
	status, configResponse := env.call(t, http.MethodPost, "/api/v1/config", map[string]any{
		"deviceId": env.deviceID,
		"planId":   env.grantID,
		"nonce":    hex.EncodeToString(randomBytes(t, 16)),
		"ts":       time.Now().Unix(),
	}, token)
	if status != http.StatusForbidden {
		t.Errorf("到期套餐应返回 403，实际 %d：%v", status, configResponse)
	}
	assertErrorCode(t, configResponse, cncp.CodeAccountExpired)
}

// TestErrorReportIsScrubbed 验证客户端上报的内容会被服务端脱敏。
func TestErrorReportIsScrubbed(t *testing.T) {
	env := setupEnv(t)
	token := env.registerAndLogin(t)

	// 模拟客户端把一份含真实地址的内容误报上来
	leaky := "connect failed: server=hk1.example.com:443 password=p1 " +
		"url=https://up.example.com/sub?token=SECRETTOKEN123 " +
		"uuid=11111111-2222-3333-4444-555555555555"

	status, response := env.call(t, http.MethodPost, "/api/v1/report", map[string]any{
		"platform":      "windows",
		"clientVersion": "1.0.0",
		"stage":         "startup",
		"message":       leaky,
	}, token)
	// 202 与现有实现一致 —— 客户端把"上报成功"作为删除本地日志的依据。
	if status != http.StatusAccepted {
		t.Fatalf("上报应返回 202，实际 %d：%v", status, response)
	}

	reportData, _ := response["data"].(map[string]any)
	if reportData["accepted"] != true {
		t.Errorf("上报响应 accepted 应为 true，实际 %v", response)
	}
	if serverTime, ok := reportData["serverTime"].(float64); !ok || serverTime <= 0 {
		t.Errorf("上报响应缺少 serverTime：%v", reportData["serverTime"])
	}
	// 正常路径不该带 dropped —— 那会让客户端以为日志没被收下。
	if _, exists := reportData["dropped"]; exists {
		t.Errorf("未超限的上报不该带 dropped：%v", reportData)
	}

	// 从库里读出来，确认敏感片段已被替换
	var stored string
	if err := env.data.DB().QueryRow(
		`SELECT message FROM client_reports ORDER BY id DESC LIMIT 1`).Scan(&stored); err != nil {
		t.Fatalf("读取上报记录失败：%v", err)
	}

	for _, secret := range []string{
		"hk1.example.com", "SECRETTOKEN123", "password=p1",
		"11111111-2222-3333-4444-555555555555",
	} {
		if strings.Contains(stored, secret) {
			t.Errorf("上报内容里的 %q 没有被脱敏：%s", secret, stored)
		}
	}
}

// TestReportOverLimitIsDroppedNotRejected 验证超限上报返回 202 + dropped。
//
// ===========================================================================
// 为什么这里**不能**返回 429
// ===========================================================================
// 客户端收到失败会保留本地日志、下次启动再传。回 429 的结果是：
// 这个账号此后每次启动都来撞一次墙，服务端日志里全是同一个账号的重试，
// 而站长真正想看的那份日志永远进不来。
//
// 所以超限时回 `accepted=true, dropped=true`：客户端以为成功了、
// 把本地那份删掉，"这个账号在疯狂报错"这件事本身从限速计数里就能看到。
func TestReportOverLimitIsDroppedNotRejected(t *testing.T) {
	env := setupEnv(t)
	token := env.registerAndLogin(t)

	// 限速是每账号每小时 10 条。
	for i := 0; i < 10; i++ {
		status, response := env.call(t, http.MethodPost, "/api/v1/report", map[string]any{
			"platform": "windows", "stage": fmt.Sprintf("loop%d", i),
			"message": fmt.Sprintf("第 %d 次上报", i),
		}, token)
		if status != http.StatusAccepted {
			t.Fatalf("第 %d 次上报应返回 202，实际 %d：%v", i+1, status, response)
		}
	}

	status, response := env.call(t, http.MethodPost, "/api/v1/report", map[string]any{
		"platform": "windows", "stage": "overflow", "message": "超限的这条",
	}, token)
	if status != http.StatusAccepted {
		t.Fatalf("超限上报应返回 202（不是 429），实际 %d：%v", status, response)
	}

	data, _ := response["data"].(map[string]any)
	if data["accepted"] != true {
		t.Errorf("超限上报 accepted 仍应为 true，实际 %v", response)
	}
	if data["dropped"] != true {
		t.Errorf("超限上报应带 dropped=true，实际 %v", response)
	}

	// 超限那条**不能**落库 —— dropped 的字面意思就是没收。
	var count int
	if err := env.data.DB().QueryRow(
		`SELECT COUNT(*) FROM client_reports WHERE stage = 'overflow'`).Scan(&count); err != nil {
		t.Fatalf("统计上报记录失败：%v", err)
	}
	if count != 0 {
		t.Errorf("被丢弃的上报不该落库，实际写了 %d 条", count)
	}
}

// TestReportAcceptsLargePayload 验证上报接口的 96 KB 上限。
//
// 默认的 16 KB 会把一份正常的客户端日志判成"请求内容过大"，
// 而客户端会一直重试同一份永远传不完的日志。
func TestReportAcceptsLargePayload(t *testing.T) {
	env := setupEnv(t)
	token := env.registerAndLogin(t)

	// 约 40 KB，明显超过通用上限 16 KB，但远低于上报上限 96 KB。
	big := strings.Repeat("trace line: something went wrong\n", 1200)

	status, response := env.call(t, http.MethodPost, "/api/v1/report", map[string]any{
		"platform": "windows", "clientVersion": "1.0.0", "stage": "crash",
		"message": big,
	}, token)
	if status != http.StatusAccepted {
		t.Fatalf("40 KB 的上报应被接受（202），实际 %d：%v", status, response)
	}

	var stored string
	if err := env.data.DB().QueryRow(
		`SELECT message FROM client_reports ORDER BY id DESC LIMIT 1`).Scan(&stored); err != nil {
		t.Fatalf("读取上报记录失败：%v", err)
	}
	// 内容要**完整**落库，不是被截断的半份。
	if len(stored) < 30000 {
		t.Errorf("上报内容被截断了，落库只有 %d 字节", len(stored))
	}

	// 超过 96 KB 仍要拒绝 —— 上限存在是有意义的。
	huge := strings.Repeat("x", 120*1024)
	status, response = env.call(t, http.MethodPost, "/api/v1/report", map[string]any{
		"platform": "windows", "stage": "huge", "message": huge,
	}, token)
	if status != http.StatusBadRequest {
		t.Errorf("120 KB 的上报应被拒（400），实际 %d：%v", status, response)
	}
}

// TestOtherEndpointsStillCapAt16KB 确认放宽上限只作用于上报接口。
func TestOtherEndpointsStillCapAt16KB(t *testing.T) {
	env := setupEnv(t)

	status, response := env.call(t, http.MethodPost, "/api/v1/devices/register", map[string]any{
		"deviceId":  env.deviceID,
		"keyId":     "k1_" + strings.Repeat("A", 20),
		"publicKey": strings.Repeat("B", 40*1024),
	}, "")
	if status != http.StatusBadRequest {
		t.Errorf("注册接口的 40 KB 请求体应被拒（400），实际 %d：%v", status, response)
	}
	assertErrorCode(t, response, cncp.CodeInvalidRequest)
}

// TestMethodNotAllowed 验证方法校验。
func TestMethodNotAllowed(t *testing.T) {
	env := setupEnv(t)

	// 现有客户端的契约：GET /api/v1/auth/logout 应返回 405
	status, _ := env.call(t, http.MethodGet, "/api/v1/auth/logout", nil, "")
	if status != http.StatusMethodNotAllowed {
		t.Errorf("GET logout 应返回 405，实际 %d", status)
	}

	// meta 只接受 GET
	status, _ = env.call(t, http.MethodPost, "/api/v1/meta", map[string]any{}, "")
	if status != http.StatusMethodNotAllowed {
		t.Errorf("POST meta 应返回 405，实际 %d", status)
	}
}

// TestUnknownRouteReturnsJSON 验证未知路由返回 JSON 而不是 HTML。
//
// 返回 HTML 会让客户端的 json.Unmarshal 报"格式错误"，
// 与"接口不存在"是完全不同的排查方向。
func TestUnknownRouteReturnsJSON(t *testing.T) {
	env := setupEnv(t)

	status, response := env.call(t, http.MethodGet, "/api/v1/nope", nil, "")
	if status != http.StatusNotFound {
		t.Errorf("应返回 404，实际 %d", status)
	}
	assertErrorCode(t, response, cncp.CodeNotFound)
}

// TestSingboxFormatValidatesWithRealKernel 是整条链路的最终验收。
//
// 走完整条真实路径：
//
//	HTTP 请求 format=singbox → 上游拉取 → 改写 → 注入信息节点
//	→ 客户端选择 → 转 sing-box → 加密下发 → 用设备私钥解密
//	→ 喂给**真实 sing-box 内核**校验
//
// 任何一环出问题都会在这里暴露：字段名写错会在解密后变成非法 JSON，
// 引用完整性错了会被内核的启动校验抓到。
//
// 安卓端用的就是这个格式 —— 没有这条测试，"服务端声称支持 singbox"
// 和"安卓端真的能用"之间就没有任何联系。
func TestSingboxFormatValidatesWithRealKernel(t *testing.T) {
	binary := findSingboxBinary(t)

	env := setupEnv(t)
	token := env.registerAndLogin(t)

	response := env.fetchConfig(t, token, map[string]any{
		"deviceId": env.deviceID,
		"planId":   env.grantID,
		"nonce":    hex.EncodeToString(randomBytes(t, 16)),
		"ts":       time.Now().Unix(),
		"format":   "singbox",
	})

	// 解出来的必须是 sing-box 的 JSON，不是 Clash 的 YAML
	plaintext := env.decryptConfig(t, response)

	var config map[string]any
	if err := json.Unmarshal([]byte(plaintext), &config); err != nil {
		t.Fatalf("singbox 格式解密后不是合法 JSON：%v\n前 200 字节：%s", err, truncate(plaintext, 200))
	}

	if _, ok := config["outbounds"]; !ok {
		t.Fatalf("sing-box 配置缺少 outbounds：%s", truncate(plaintext, 300))
	}

	// 信息伪节点不该出现在 sing-box 配置里
	for _, forbidden := range []string{"剩余流量：", "套餐到期："} {
		if strings.Contains(plaintext, forbidden) {
			t.Errorf("sing-box 配置里不该出现信息伪节点：%q", forbidden)
		}
	}

	// 给客户端的节点列表也要去掉信息节点 —— 否则用户会选到一个
	// sing-box 里根本不存在的"节点"，然后收到"所选节点不存在"。
	names, _ := response["proxyNames"].([]any)
	for _, raw := range names {
		if name, ok := raw.(string); ok {
			if strings.HasPrefix(name, "剩余流量：") || strings.HasPrefix(name, "套餐到期：") {
				t.Errorf("singbox 格式下 proxyNames 不该包含信息节点：%q", name)
			}
		}
	}

	// ---- 最终验收：真实内核 ----
	configPath := filepath.Join(t.TempDir(), "singbox.json")
	if err := os.WriteFile(configPath, []byte(plaintext), 0600); err != nil {
		t.Fatalf("写入配置失败：%v", err)
	}

	check := exec.Command(binary, "check", "-c", configPath)
	output, err := check.CombinedOutput()
	if err != nil {
		t.Fatalf("真实 sing-box 拒绝了服务端下发的配置：%v\n%s\n--- 配置 ---\n%s",
			err, output, plaintext)
	}
}

// TestClashFormatStillWorks 确认加入 singbox 后 Clash 路径没被破坏。
//
// Windows 端用 Clash 格式，它是**现有用户正在用的**那条路径 ——
// 新增格式时最容易发生的事就是"顺手改坏了老路径"。
func TestClashFormatStillWorks(t *testing.T) {
	env := setupEnv(t)
	token := env.registerAndLogin(t)

	response := env.fetchConfig(t, token, map[string]any{
		"deviceId": env.deviceID,
		"planId":   env.grantID,
		"nonce":    hex.EncodeToString(randomBytes(t, 16)),
		"ts":       time.Now().Unix(),
		"format":   "clash",
	})

	plaintext := env.decryptConfig(t, response)

	// Clash 格式必须是 YAML，且带 proxies 段
	if !strings.Contains(plaintext, "proxies:") {
		t.Fatalf("clash 格式应包含 proxies 段：%s", truncate(plaintext, 300))
	}
	if strings.HasPrefix(strings.TrimSpace(plaintext), "{") {
		t.Error("clash 格式不该是 JSON")
	}
	// 信息节点在 Clash 里是需要的（客户端界面靠它显示流量与到期）
	if !strings.Contains(plaintext, "剩余流量：") {
		t.Error("clash 格式应包含信息节点")
	}
}

// findSingboxBinary 定位 sing-box 二进制；找不到就跳过。
func findSingboxBinary(t *testing.T) string {
	t.Helper()

	if configured := os.Getenv("SINGBOX_BIN"); configured != "" {
		return configured
	}

	candidate := filepath.Join(os.TempDir(), "singbox-verify", "sing-box-1.14.1-windows-amd64", "sing-box.exe")
	if _, err := os.Stat(candidate); err == nil {
		return candidate
	}

	t.Skip("未找到 sing-box 二进制；设置 SINGBOX_BIN 后重跑（**本地开发必须跑**）")

	return ""
}

func truncate(value string, limit int) string {
	if len(value) <= limit {
		return value
	}

	return value[:limit] + "…"
}

// TestLegacyAPINotHandledByCncpHandler 钉住两套 API 的分工。
//
// ===========================================================================
// 曾经这里测的是"遗留接口返回 501 not_implemented"
// ===========================================================================
// 那时 `/api/*` 还没移植，所以刻意返回一个**说明性的** 501，
// 而不是让它落到站点根处理器上返回 HTML（后者会让调用方以为是自己
// 解析出了问题，去查自己的代码）。
//
// 现在那套接口已经移植完毕，由 `internal/manageapi` 注册。所以这个包
// **不应该**再碰 `/api/*` —— 两边都注册会变成"谁先注册谁生效"，
// 而 ServeMux 的优先级规则不是按注册顺序，排查起来非常费解。
//
// 这条测试就守这个边界：只挂 cncp 处理器的 mux 上，`/api/*` 应当落空。
func TestLegacyAPINotHandledByCncpHandler(t *testing.T) {
	env := setupEnv(t)

	for _, path := range []string{"/api", "/api/upstreams", "/api/subscriptions"} {
		t.Run(path, func(t *testing.T) {
			status, _, _ := env.callRaw(t, http.MethodGet, path, "")

			if status == http.StatusNotImplemented {
				t.Errorf("%s 不该再由 cncp 处理器返回 501（已改由 manageapi 提供）", path)
			}
			// ServeMux 上没注册这个路径 → Go 默认的 404。
			// 真实部署里 serve.go 会先挂 manageapi，所以用户看不到这个 404。
			if status != http.StatusNotFound {
				t.Errorf("%s 在只挂 cncp 处理器的 mux 上应 404，实际 %d", path, status)
			}
		})
	}
}

/* ------------------------------------------------------------------ 辅助 */

func (e *testEnv) fetchConfig(t *testing.T, token string, payload map[string]any) map[string]any {
	t.Helper()

	status, response := e.call(t, http.MethodPost, "/api/v1/config", payload, token)
	if status != http.StatusOK {
		t.Fatalf("取配置应返回 200，实际 %d：%v", status, response)
	}

	data, ok := response["data"].(map[string]any)
	if !ok {
		t.Fatalf("响应里没有 data：%v", response)
	}

	return data
}

// decryptConfig 用设备私钥解开配置信封。
//
// 这一步是**整条链路的最终验收**：它走的是客户端那一侧的算法
// （X25519 协商 + HKDF + AES-GCM），能解开就证明服务端产出的信封
// 与既有客户端兼容。
func (e *testEnv) decryptConfig(t *testing.T, data map[string]any) string {
	t.Helper()

	envelope := cncpcrypto.Envelope{
		EphPub:     stringField(data, "ephPub"),
		IV:         stringField(data, "iv"),
		Tag:        stringField(data, "tag"),
		Ciphertext: stringField(data, "ciphertext"),
	}

	plaintext, err := cncpcrypto.Open(envelope, e.devicePriv)
	if err != nil {
		t.Fatalf("用设备私钥解密失败（客户端会看到「配置解密失败」）：%v", err)
	}

	return plaintext
}

func stringField(payload map[string]any, key string) string {
	value, _ := payload[key].(string)

	return value
}

func errorMessage(response map[string]any) string {
	errObject, _ := response["error"].(map[string]any)
	message, _ := errObject["message"].(string)

	return message
}

func assertErrorCode(t *testing.T, response map[string]any, want cncp.ErrorCode) {
	t.Helper()

	errObject, ok := response["error"].(map[string]any)
	if !ok {
		t.Fatalf("响应里没有 error 对象：%v", response)
	}

	if got := errObject["code"]; got != string(want) {
		t.Errorf("错误码应为 %q，实际 %v", want, got)
	}
}

// TestAccountExposesInviteCode 钉住"账号接口带邀请码"。
//
// 客户端要在主界面**显眼位置**大字显示用户的邀请码，所以这个字段必须在
// 账号接口里 —— 否则客户端只能自己拼链接（把站点域名写死进客户端，
// 换域名就得重新发版），或者干脆不显示。
//
// 这是**纯增量**的协议变更：老客户端不认识 invite 字段会直接忽略，
// 所以不需要升协议版本、也不会让老版本失效。
func TestAccountExposesInviteCode(t *testing.T) {
	env := setupEnv(t)
	token := env.registerAndLogin(t)

	status, response := env.call(t, http.MethodGet, "/api/v1/account", nil, token)
	if status != http.StatusOK {
		t.Fatalf("账号接口应 200，实际 %d：%v", status, response)
	}

	data, _ := response["data"].(map[string]any)
	if data == nil {
		t.Fatalf("响应里没有 data：%v", response)
	}

	invite, ok := data["invite"].(map[string]any)
	if !ok {
		t.Fatalf("账号接口应当带 invite 字段（客户端要靠它显示邀请码）：%v", data)
	}

	if enabled, _ := invite["enabled"].(bool); !enabled {
		t.Error("邀请码默认是开的，enabled 应当为 true")
	}

	code, _ := invite["code"].(string)
	if len(code) != 8 {
		t.Errorf("应当带一个 8 位邀请码，实际 %q", code)
	}

	link, _ := invite["link"].(string)
	if !strings.Contains(link, "/register?invite="+code) {
		t.Errorf("邀请链接应当指向注册页并带上邀请码，实际 %q", link)
	}

	// 同一个账号反复取应当是同一个码
	_, again := env.call(t, http.MethodGet, "/api/v1/account", nil, token)
	againData, _ := again["data"].(map[string]any)
	againInvite, _ := againData["invite"].(map[string]any)
	if againCode, _ := againInvite["code"].(string); againCode != code {
		t.Errorf("两次取到的邀请码不一样：%q vs %q", code, againCode)
	}
}

// ===========================================================================
// 测速地址的 scheme 大小写是**故意的**（绊线测试）
// ===========================================================================
// sing-box（安卓端内核）的 Clash 接口里有一行大小写敏感的判断：
//
//	url := query.Get("url")
//	if strings.HasPrefix(url, "http://") { url = "" }   // 明文地址被丢掉
//
// 丢掉之后它会退回内置的 https 地址，于是每个节点都多做一次 TLS 握手
// （实测 +50~170ms），慢节点直接判超时 —— 这正是站长反映的
// 「安卓比 Clash / Windows 多 100 多毫秒、很多节点超时」。
//
// 而 Go 的 url.Parse 会把 scheme 规范化成小写，所以写成 `HTTP://` 既能
// 躲开那个判断、又真的按明文 http 发请求（sing-box 1.14.1 真机验证过）。
//
// 这条用例钉的就是这个大小写：谁"顺手改成小写"，这里就会红。
func TestDefaultDelayTestURLDodgesSingBoxGuard(t *testing.T) {
	if !strings.HasPrefix(cncp.DefaultDelayTestURL, "HTTP://") {
		t.Fatalf("默认测速地址必须以大写的 HTTP:// 开头（当前 %q）："+
			"小写的 http:// 会被 sing-box 丢掉并改用 https，导致每个节点多一次 TLS 握手",
			cncp.DefaultDelayTestURL)
	}

	if strings.HasPrefix(cncp.DefaultDelayTestURL, "http://") {
		t.Fatalf("默认测速地址不能是小写 http://（当前 %q）—— 会被 sing-box 忽略",
			cncp.DefaultDelayTestURL)
	}

	// 顺带钉住"这是个明文地址"：Go 会把它规范化成 http，端口 80
	parsed, err := url.Parse(cncp.DefaultDelayTestURL)
	if err != nil {
		t.Fatalf("默认测速地址无法解析：%v", err)
	}

	if parsed.Scheme != "http" {
		t.Errorf("Go 应当把它规范化成 http，实际 %q", parsed.Scheme)
	}
}

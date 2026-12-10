package cncp_test

import (
	"bytes"
	"crypto/ecdh"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/cupzz/cncp-server/internal/cncpcrypto"
	"github.com/cupzz/cncp-server/internal/store"
)

// ===========================================================================
// 「在线用户」页的客户端版本
// ===========================================================================
// 用户报的现象：新版本安卓/Windows 客户端连上来之后，后台「在线用户」里
// 版本那一列一直显示「未知（注册于旧版本）」。
//
// 根因不是客户端没上报 —— 客户端每次启动都会调 devices/register 并带上
// appVersion（Windows 的心跳与登录都不带版本，注册是唯一的来源）。
// 问题在服务端：SetDeviceVersion 那一句被写在了 UpsertDevice 的
// **失败分支**里，只有插入失败才会执行；新设备注册成功反而永远不写版本。
//
// 所以这几个用例必须走**真实 HTTP 注册接口**再看库里的结果 ——
// 直接调 store.SetDeviceVersion 测不到"服务端有没有调用它"。

// onlineClientVersion 读回「在线用户」页上这台设备的版本号。
func onlineClientVersion(t *testing.T, env *testEnv) string {
	t.Helper()

	now := time.Now()

	// 在线用户是 connection_cursor JOIN devices 出来的：
	// 没有心跳游标行就不会出现在页面里。
	if err := env.data.TouchConnectionCursor(env.deviceID, env.accountID, now.Unix()); err != nil {
		t.Fatalf("写心跳游标失败：%v", err)
	}

	users, err := env.data.OnlineUsers(now.Add(-5*time.Minute).Unix(), now.Format("2006-01-02"))
	if err != nil {
		t.Fatalf("读取在线用户失败：%v", err)
	}

	for _, user := range users {
		if user.DeviceID == env.deviceID {
			return user.ClientVersion
		}
	}

	t.Fatalf("在线用户里没有这台设备（%s），实际 %d 台", env.deviceID, len(users))

	return ""
}

// 新设备注册时就该记下版本 —— 这是用户看到「未知」的那条路径。
func TestNewDeviceRecordsClientVersion(t *testing.T) {
	env := setupEnv(t)

	env.registerDeviceWithVersion(t, "1.3.32")

	if got := onlineClientVersion(t, env); got != "1.3.32" {
		t.Fatalf("「在线用户」页的版本应当为 1.3.32，实际 %q（空串 = 页面显示「未知」）", got)
	}
}

// 用户升级客户端之后，重复注册必须把版本刷成新的。
func TestReRegisterRefreshesClientVersion(t *testing.T) {
	env := setupEnv(t)

	env.registerDeviceWithVersion(t, "1.3.31")
	if got := onlineClientVersion(t, env); got != "1.3.31" {
		t.Fatalf("首次注册后版本应为 1.3.31，实际 %q", got)
	}

	// 同一个 deviceId、同一把公钥，只是版本变了：这是"用户升级后重新打开客户端"。
	env.registerDeviceWithVersion(t, "1.3.32")
	if got := onlineClientVersion(t, env); got != "1.3.32" {
		t.Fatalf("升级后版本应刷新为 1.3.32，实际 %q", got)
	}
}

// 不带版本的重复注册（Windows 客户端的注册体里没有 appVersion 之外的差异，
// 老客户端则完全没有）不能把已经记下的版本抹成空。
func TestReRegisterWithoutVersionKeepsClientVersion(t *testing.T) {
	env := setupEnv(t)

	env.registerDeviceWithVersion(t, "1.3.32")

	// 老客户端/异常输入：appVersion 缺省为空串。
	env.registerDeviceWithVersion(t, "")

	if got := onlineClientVersion(t, env); got != "1.3.32" {
		t.Fatalf("空版本注册不该清掉已记录的版本，实际 %q", got)
	}
}

// 版本记录失败不能影响注册本身（版本只用于展示，不该让用户登不上去）。
// 这里用"注册接口必须仍然返回 201"间接钉住：真正的失败注入在
// rememberDeviceVersion 内是 slog.Warn，不改变返回值。
func TestRegisterSucceedsEvenWhenVersionMissing(t *testing.T) {
	env := setupEnv(t)

	status, response := env.call(t, http.MethodPost, "/api/v1/devices/register", map[string]any{
		"deviceId":  env.deviceID,
		"keyId":     "ck_test",
		"publicKey": "",
		"name":      "测试设备",
		"platform":  "windows",
	}, "")
	if status == http.StatusCreated {
		t.Fatalf("公钥为空时不该注册成功：%v", response)
	}

	// 真正的契约：带合法公钥、但不带版本的注册必须成功。
	env.registerDeviceWithVersion(t, "")

	// 设备存在，只是版本那列为空 —— 页面会显示「未知」，但不影响登录。
	var found bool

	now := time.Now()
	if err := env.data.TouchConnectionCursor(env.deviceID, env.accountID, now.Unix()); err != nil {
		t.Fatalf("写心跳游标失败：%v", err)
	}

	users, err := env.data.OnlineUsers(now.Add(-5*time.Minute).Unix(), now.Format("2006-01-02"))
	if err != nil {
		t.Fatalf("读取在线用户失败：%v", err)
	}

	for _, user := range users {
		if user.DeviceID == env.deviceID {
			found = true
		}
	}

	if !found {
		t.Fatal("不带版本的设备也应该出现在在线用户里")
	}
}

// 老客户端（Windows 1.3.31 及更早）的注册体里**没有 appVersion**，
// 只能从 User-Agent 取。少了这条兜底，这些用户升级之前，
// 后台版本列永远是「未知」，而他们恰恰是最可能"还没升级"的那批人。
func TestVersionFallsBackToUserAgent(t *testing.T) {
	env := setupEnv(t)

	// 手写这个请求：e.call 会把 UA 设成默认值，而这里要正是一个老客户端的 UA。
	publicKey, err := ecdh.X25519().NewPrivateKey(env.devicePriv)
	if err != nil {
		t.Fatalf("构造设备公钥失败：%v", err)
	}

	body, err := json.Marshal(map[string]any{
		"deviceId":  env.deviceID,
		"keyId":     cncpcrypto.PublicKeyID(publicKey.PublicKey().Bytes()),
		"publicKey": base64.StdEncoding.EncodeToString(publicKey.PublicKey().Bytes()),
		"name":      "老客户端",
		"platform":  "windows",
		// 刻意不发 appVersion
	})
	if err != nil {
		t.Fatalf("构造请求体失败：%v", err)
	}

	request, err := http.NewRequest(
		http.MethodPost,
		env.server.URL+"/api/v1/devices/register",
		bytes.NewReader(body),
	)
	if err != nil {
		t.Fatalf("构造请求失败：%v", err)
	}

	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("User-Agent", "ClashClient/1.3.31")

	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatalf("请求注册接口失败：%v", err)
	}

	defer response.Body.Close()

	if payload, _ := io.ReadAll(response.Body); response.StatusCode != http.StatusCreated {
		t.Fatalf("注册应返回 201，实际 %d：%s", response.StatusCode, payload)
	}

	if got := onlineClientVersion(t, env); got != "1.3.31" {
		t.Fatalf("没有 appVersion 时应从 UA 取到 1.3.31，实际 %q", got)
	}
}

// 请求体里的 appVersion 优先于 UA —— 升级后的客户端两个都有，
// 而 UA 里的版本是编译期写死的，理论上可能与请求体不同（我们只信请求体）。
func TestBodyVersionWinsOverUserAgent(t *testing.T) {
	env := setupEnv(t)

	publicKey, err := ecdh.X25519().NewPrivateKey(env.devicePriv)
	if err != nil {
		t.Fatalf("构造设备公钥失败：%v", err)
	}

	body, err := json.Marshal(map[string]any{
		"deviceId":   env.deviceID,
		"keyId":      cncpcrypto.PublicKeyID(publicKey.PublicKey().Bytes()),
		"publicKey":  base64.StdEncoding.EncodeToString(publicKey.PublicKey().Bytes()),
		"name":       "新客户端",
		"platform":   "windows",
		"appVersion": "1.3.32",
	})
	if err != nil {
		t.Fatalf("构造请求体失败：%v", err)
	}

	request, err := http.NewRequest(
		http.MethodPost,
		env.server.URL+"/api/v1/devices/register",
		bytes.NewReader(body),
	)
	if err != nil {
		t.Fatalf("构造请求失败：%v", err)
	}

	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("User-Agent", "ClashClient/1.3.31")

	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatalf("请求注册接口失败：%v", err)
	}

	defer response.Body.Close()

	if payload, _ := io.ReadAll(response.Body); response.StatusCode != http.StatusCreated {
		t.Fatalf("注册应返回 201，实际 %d：%s", response.StatusCode, payload)
	}

	if got := onlineClientVersion(t, env); got != "1.3.32" {
		t.Fatalf("请求体版本应优先，期望 1.3.32，实际 %q", got)
	}
}

// 顺带钉住 store 层的前提：SetDeviceVersion 遇到空串是**什么都不做**，
// 而不是把列清空（否则老客户端一次注册就会抹掉版本）。
func TestSetDeviceVersionIgnoresEmpty(t *testing.T) {
	handle, err := store.Open(t.TempDir() + "/cncp.db")
	if err != nil {
		t.Fatalf("打开数据库失败：%v", err)
	}

	t.Cleanup(func() { handle.Close() })

	now := time.Now()

	if err := handle.UpsertDevice(store.Device{
		DeviceID: "d_v", Name: "x", Platform: "windows", Status: "active",
		CreatedAt: now.Unix(), LastSeenAt: now.Unix(),
	}); err != nil {
		t.Fatalf("写入设备失败：%v", err)
	}

	if err := handle.SetDeviceVersion("d_v", "1.3.32"); err != nil {
		t.Fatalf("写版本失败：%v", err)
	}

	if err := handle.SetDeviceVersion("d_v", ""); err != nil {
		t.Fatalf("空版本不该报错：%v", err)
	}

	if err := handle.TouchConnectionCursor("d_v", "", now.Unix()); err != nil {
		t.Fatalf("写心跳游标失败：%v", err)
	}

	users, err := handle.OnlineUsers(now.Add(-5*time.Minute).Unix(), now.Format("2006-01-02"))
	if err != nil {
		t.Fatalf("读取在线用户失败：%v", err)
	}

	if len(users) != 1 || users[0].ClientVersion != "1.3.32" {
		t.Fatalf("空版本写入应被忽略，实际 %+v", users)
	}
}

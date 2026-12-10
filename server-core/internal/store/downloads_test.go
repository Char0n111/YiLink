package store_test

import (
	"path/filepath"
	"testing"

	"github.com/cupzz/cncp-server/internal/store"
)

// ===========================================================================
// 分平台下载地址
// ===========================================================================
// 这个函数有三个调用方（客户端 meta、后台设置页、后台用户管理页），
// 规则一旦分叉，表现是"设置页显示一个地址、客户端却在用另一个"——
// 站长改了半天没反应，而两边都没报错。
//
// 钉住两件事：
//  1. Windows 那条要能回退到拆分前的 `client_download_url`（线上已填的不能失效）
//  2. 安卓那条**绝不能**回退 —— 那个地址指向 exe，安卓用户点了打不开
func TestPlatformDownloadURLs(t *testing.T) {
	open := func(t *testing.T) *store.Store {
		t.Helper()

		handle, err := store.Open(filepath.Join(t.TempDir(), "cncp.db"))
		if err != nil {
			t.Fatalf("打开数据库失败：%v", err)
		}
		t.Cleanup(func() { handle.Close() })

		return handle
	}

	set := func(t *testing.T, handle *store.Store, key, value string) {
		t.Helper()

		if err := handle.SetSetting(key, value, "public"); err != nil {
			t.Fatalf("写设置 %s 失败：%v", key, err)
		}
	}

	t.Run("都没配就都是空", func(t *testing.T) {
		windows, android := open(t).PlatformDownloadURLs()
		if windows != "" || android != "" {
			t.Fatalf("没配时应当都是空串，实际 %q / %q", windows, android)
		}
	})

	t.Run("只有拆分前的旧设置：Windows 回退用它，安卓留空", func(t *testing.T) {
		handle := open(t)
		set(t, handle, "client_download_url", "https://old.example.com/ClashClient.zip")

		windows, android := handle.PlatformDownloadURLs()
		if windows != "https://old.example.com/ClashClient.zip" {
			t.Errorf("Windows 应当回退到旧的 client_download_url，实际 %q", windows)
		}
		if android != "" {
			t.Errorf("安卓**不能**回退到旧地址（那是 Windows 包），实际 %q", android)
		}
	})

	t.Run("新设置优先于旧设置", func(t *testing.T) {
		handle := open(t)
		set(t, handle, "client_download_url", "https://old.example.com/ClashClient.zip")
		set(t, handle, "windows_download_url", "https://new.example.com/ClashClient-Setup.exe")

		windows, _ := handle.PlatformDownloadURLs()
		if windows != "https://new.example.com/ClashClient-Setup.exe" {
			t.Errorf("配了 windows_download_url 就不该再看旧键，实际 %q", windows)
		}
	})

	t.Run("两个平台各取各的，互不影响", func(t *testing.T) {
		handle := open(t)
		set(t, handle, "windows_download_url", "https://dl.example.com/setup.exe")
		set(t, handle, "android_download_url", "https://dl.example.com/app.apk")

		windows, android := handle.PlatformDownloadURLs()
		if windows != "https://dl.example.com/setup.exe" {
			t.Errorf("Windows 地址不对：%q", windows)
		}
		if android != "https://dl.example.com/app.apk" {
			t.Errorf("安卓地址不对：%q", android)
		}
	})

	t.Run("只配了安卓：Windows 必须留空，不能拿 apk 顶上", func(t *testing.T) {
		handle := open(t)
		set(t, handle, "android_download_url", "https://dl.example.com/app.apk")

		windows, android := handle.PlatformDownloadURLs()
		if windows != "" {
			t.Errorf("只配了安卓时 Windows 必须是空（客户端据此提示联系客服），实际 %q", windows)
		}
		if android != "https://dl.example.com/app.apk" {
			t.Errorf("安卓地址不对：%q", android)
		}
	})

	t.Run("首尾空格要吃掉", func(t *testing.T) {
		handle := open(t)
		set(t, handle, "windows_download_url", "  https://dl.example.com/setup.exe  ")

		windows, _ := handle.PlatformDownloadURLs()
		if windows != "https://dl.example.com/setup.exe" {
			t.Errorf("地址两端的空格没被去掉，实际 %q", windows)
		}
	})
}

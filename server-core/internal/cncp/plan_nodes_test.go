package cncp

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/cupzz/cncp-server/internal/store"
)

// 套餐节点勾选面板的取数：**必须覆盖所有已启用线路**。
//
// ===========================================================================
// 这一组测试盯着线上真出过的问题
// ===========================================================================
// 该面板原来复用"预览改写"的取数路径，而那条路径是
// FirstEnabledUpstream() —— 只取**第一条**启用的上游。站点只有一条上游时
// 完全看不出问题；一旦挂了两条以上，套餐页的节点勾选就永远只列出第一条
// 线路的节点，站长在界面上根本看不到别的线路（现象："过滤节点只有一个
// 线路"）。
//
// 更隐蔽的是它连保存都会连带删数据：勾选框里没有别的线路的节点，
// 保存一次就按"没勾 = 取消勾选"把那条线路的名单清空了。
//
// 所以这里断言三件事：
//  1. 每条启用线路各有一组，顺序稳定（按上游 id 升序）；
//  2. 每组只含自己那条线路的节点，不能串线；
//  3. 单条线路取不到只让它自己那组带错误，别的组照常可用。

// stubUpstream 起一个返回固定节点名的"上游订阅"桩，返回它的地址。
func stubUpstream(t *testing.T, names ...string) string {
	t.Helper()

	var builder string

	builder += "proxies:\n"
	for index, name := range names {
		builder += fmt.Sprintf(
			"  - name: %q\n    type: ss\n    server: node%d.example.com\n    port: 443\n    cipher: aes-128-gcm\n    password: pw\n",
			name, index)
	}

	builder += "proxy-groups:\n  - name: PROXY\n    type: select\n    proxies:\n"
	for _, name := range names {
		builder += fmt.Sprintf("      - %q\n", name)
	}

	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Content-Type", "text/yaml")
		_, _ = io.WriteString(writer, builder)
	}))
	t.Cleanup(server.Close)

	return server.URL
}

func upsertUpstream(t *testing.T, data *store.Store, id int64, name, url string, enabled bool) {
	t.Helper()

	if err := data.UpsertUpstream(store.Upstream{
		ID: id, Name: name, URL: url, Enabled: enabled, ServiceStatus: "normal",
	}); err != nil {
		t.Fatalf("写入上游 %s 失败：%v", name, err)
	}
}

func TestPlanNodeGroupsCoversEveryEnabledUpstream(t *testing.T) {
	service, data := popupTestService(t)

	first := stubUpstream(t, "香港 01", "香港 02")
	second := stubUpstream(t, "日本 01", "日本 02")

	broken := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(broken.Close)

	upsertUpstream(t, data, 1, "线路一", first, true)
	upsertUpstream(t, data, 2, "线路二", second, true)
	// 停用的线路不该出现在面板里（站长关掉一条线就是要它不上线）
	upsertUpstream(t, data, 3, "已停用线路", first, false)
	upsertUpstream(t, data, 4, "坏线路", broken.URL, true)

	groups := service.PlanNodeGroups(context.Background(), nil)

	if len(groups) != 3 {
		t.Fatalf("应当只列出 3 条启用的线路（停用的不算），实际 %d 条：%+v", len(groups), groups)
	}

	wantOrder := []string{"线路一", "线路二", "坏线路"}
	for index, want := range wantOrder {
		if groups[index].Upstream != want {
			t.Errorf("第 %d 组应当是线路 %q，实际 %q", index, want, groups[index].Upstream)
		}
	}

	// 每条线路只含自己的节点 —— 串线会让站长在 A 线路里勾到 B 线路的节点
	if got := groups[0].Nodes; len(got) != 2 || got[0] != "香港 01" || got[1] != "香港 02" {
		t.Errorf("线路一的节点不对：%v", got)
	}

	if got := groups[1].Nodes; len(got) != 2 || got[0] != "日本 01" || got[1] != "日本 02" {
		t.Errorf("线路二的节点不对：%v", got)
	}

	for _, index := range []int{0, 1} {
		if groups[index].Error != "" {
			t.Errorf("线路 %q 不该有错误，实际 %q", groups[index].Upstream, groups[index].Error)
		}
	}

	// 坏线路只影响它自己那一组
	if groups[2].Error == "" {
		t.Error("坏线路应当带一条错误说明")
	}

	if len(groups[2].Nodes) != 0 {
		t.Errorf("坏线路不该有节点，实际 %v", groups[2].Nodes)
	}
}

func TestPlanNodeNamesMergesAllLinesAndDedupes(t *testing.T) {
	service, data := popupTestService(t)

	// 两条线路各有一个同名节点（共用入口很常见），合并后只能出现一次
	upsertUpstream(t, data, 1, "线路一", stubUpstream(t, "香港 01", "公共 入口"), true)
	upsertUpstream(t, data, 2, "线路二", stubUpstream(t, "日本 01", "公共 入口"), true)

	names, label, err := service.PlanNodeNames(context.Background(), nil)
	if err != nil {
		t.Fatalf("取节点名失败：%v", err)
	}

	want := []string{"香港 01", "公共 入口", "日本 01"}
	if len(names) != len(want) {
		t.Fatalf("应当合并出 %d 个节点名，实际 %d 个：%v", len(want), len(names), names)
	}

	for index, name := range want {
		if names[index] != name {
			t.Errorf("第 %d 个应当是 %q，实际 %q（顺序按线路 id）", index, name, names[index])
		}
	}

	if label != "线路一 等 2 条线路" {
		t.Errorf("线路描述应当是「线路一 等 2 条线路」，实际 %q", label)
	}
}

func TestPlanNodeNamesFailsOnlyWhenNoLineWorks(t *testing.T) {
	service, data := popupTestService(t)

	// 一条好一条坏：不该报错，坏的只是少几个节点
	upsertUpstream(t, data, 1, "线路一", stubUpstream(t, "香港 01"), true)

	broken := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(broken.Close)

	upsertUpstream(t, data, 2, "坏线路", broken.URL, true)

	names, _, err := service.PlanNodeNames(context.Background(), nil)
	if err != nil {
		t.Fatalf("只要还有一条线路能用就不该报错，实际：%v", err)
	}

	if len(names) != 1 || names[0] != "香港 01" {
		t.Errorf("应当只拿到好线路的节点，实际 %v", names)
	}

	// 全部线路都取不到时才算失败 —— 面板要给出明确提示
	allBroken, allBrokenData := popupTestService(t)
	upsertUpstream(t, allBrokenData, 1, "坏线路", broken.URL, true)

	if _, _, err := allBroken.PlanNodeNames(context.Background(), nil); err == nil {
		t.Error("一条线路都取不到时应当报错")
	}

	// 一条上游都没配时也要报错（而不是返回空的成功）
	empty, _ := popupTestService(t)

	if _, _, err := empty.PlanNodeNames(context.Background(), nil); err == nil {
		t.Error("没有任何启用上游时应当报错")
	}
}

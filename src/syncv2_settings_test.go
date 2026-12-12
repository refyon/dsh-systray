package main

import (
	"encoding/json"
	"testing"
)

// TestSyncV2PluginTargetSatisfied 计划阶段吸收「写法差异」：本机已满足的目标不再入队，
// 版本更高 / 删除墓碑 / 非插件设置项仍按原样进入待生效（2026-12-12 现场：
// ^1.9.107 与 1.9.107 在两台机器间来回写，提示清了又回来）。
func TestSyncV2PluginTargetSatisfied(t *testing.T) {
	old := accountLocalPluginValueFn
	t.Cleanup(func() { accountLocalPluginValueFn = old })
	accountLocalPluginValueFn = func(profile, name string) (pluginOpValue, bool) {
		if name == "pkg-a" {
			return pluginOpValue{Action: "update", Spec: "1.0.2", Source: "npm", Version: "1.0.2"}, true
		}
		return pluginOpValue{}, false
	}
	v := func(x pluginOpValue) json.RawMessage { b, _ := json.Marshal(x); return b }
	key := accountPluginKey("pkg-a")

	if !syncV2PluginTargetSatisfied(key, v(pluginOpValue{Action: "update", Spec: "^1.0.2", Version: "1.0.2"})) {
		t.Fatal("同一版本、仅 spec 写法不同应视为本机已满足")
	}
	if syncV2PluginTargetSatisfied(key, v(pluginOpValue{Action: "update", Spec: "^1.0.3", Version: "1.0.3"})) {
		t.Fatal("目标版本更新时不得吞掉（应进入待生效）")
	}
	if syncV2PluginTargetSatisfied(key, v(pluginOpValue{Action: "remove"})) {
		t.Fatal("删除墓碑不得当作写法差异吞掉")
	}
	if syncV2PluginTargetSatisfied(opKeyAutostart, json.RawMessage(`true`)) {
		t.Fatal("非插件设置项不参与写法差异吸收")
	}
}

// TestSyncV2BaselineAfterSkip 跳过应用后基线必须记本机实际值：记远端写法会让下一轮同步
// 把本机写法当成新改动回传，另一台设备就会再次出现待生效。
func TestSyncV2BaselineAfterSkip(t *testing.T) {
	key := accountPluginKey("pkg-a")
	local := map[string]json.RawMessage{
		key: json.RawMessage(`{"action":"update","spec":"1.0.2","source":"npm","version":"1.0.2"}`),
	}
	target := json.RawMessage(`{"action":"update","spec":"^1.0.2","source":"npm","version":"1.0.2"}`)

	if got := string(syncV2BaselineAfterSkip(key, target, local)); got != string(local[key]) {
		t.Fatalf("基线应记本机实际值，得到 %s", got)
	}
	missing := accountPluginKey("pkg-b")
	if got := string(syncV2BaselineAfterSkip(missing, target, local)); got != string(target) {
		t.Fatalf("读不到本机值时应退回目标值，得到 %s", got)
	}
}

package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestApplyHarnessVersionForSyncUsesInPlaceUpdate(t *testing.T) {
	oldBusy := harnessOpBusy.Load()
	harnessOpBusy.Store(false)
	t.Cleanup(func() { harnessOpBusy.Store(oldBusy) })

	cur := "1.2.2"
	runs := 0
	err := applyHarnessVersionForSync("v1.2.3", func(ver string) (bool, string) {
		runs++
		if ver != "1.2.3" {
			t.Fatalf("目标版本未归一化：%q", ver)
		}
		if !harnessOpBusy.Load() {
			t.Fatal("原地更新期间必须保持更新互斥标记")
		}
		cur = "1.2.3"
		return true, "已更新"
	}, func() string { return cur }, func() bool { return false })
	if err != nil || runs != 1 || cur != "1.2.3" {
		t.Fatalf("更新未走原地更新：err=%v runs=%d cur=%s", err, runs, cur)
	}
	if harnessOpBusy.Load() {
		t.Fatal("调用方原有的空闲状态应恢复")
	}
}

func TestApplyHarnessVersionForSyncSkipsSatisfiedVersion(t *testing.T) {
	runs := 0
	err := applyHarnessVersionForSync("v1.2.3", func(string) (bool, string) {
		runs++
		return true, ""
	}, func() string { return "1.2.3" }, func() bool {
		t.Fatal("已满足的版本不应再检查安装形态")
		return false
	})
	if err != nil || runs != 0 {
		t.Fatalf("同版本不应重装：err=%v runs=%d", err, runs)
	}
}

func TestApplyHarnessVersionForSyncReportsInPlaceFailure(t *testing.T) {
	err := applyHarnessVersionForSync("1.2.3", func(string) (bool, string) {
		return false, "安装失败，已回退到 v1.2.2"
	}, func() string { return "1.2.2" }, func() bool { return false })
	if err == nil || !strings.Contains(err.Error(), "已回退到 v1.2.2") {
		t.Fatalf("原地更新失败原因未透传：%v", err)
	}
}

func TestApplyHarnessVersionForSyncVerifiesInstalledVersion(t *testing.T) {
	err := applyHarnessVersionForSync("1.2.3", func(string) (bool, string) {
		return true, "完成"
	}, func() string { return "1.2.2" }, func() bool { return false })
	if err == nil || !strings.Contains(err.Error(), "未生效") {
		t.Fatalf("安装结果未达到目标版本应报错：%v", err)
	}
}

// TestApplyPendingHarnessFailureStopsPlugins 同步页 Harness 阶段失败后不再继续插件阶段，
// 剩余插件项留在待生效（与检查更新「立即应用」同口径）。
func TestApplyPendingHarnessFailureStopsPlugins(t *testing.T) {
	setupAccountTest(t)
	setAccountState(loggedInState())

	opsJSON := `[` +
		`{"seq":1,"opId":"p1","key":"plugin:web:pkg-a","value":{"action":"remove"},"deviceId":"d","updatedAt":1},` +
		`{"seq":2,"opId":"p2","key":"setting:harness_version","value":"9.9.9-sync","deviceId":"d","updatedAt":1}]`

	oldLocal := accountLocalPluginValueFn
	accountLocalPluginValueFn = func(profile, name string) (pluginOpValue, bool) {
		return pluginOpValue{Action: "update", Spec: "^1.0.0", Source: "npm", Version: "1.0.2"}, true
	}
	t.Cleanup(func() { accountLocalPluginValueFn = oldLocal })

	oldVer, oldPlg := applyHarnessVersionFn, applyPluginOpFn
	t.Cleanup(func() { applyHarnessVersionFn, applyPluginOpFn = oldVer, oldPlg })
	applyHarnessVersionFn = func(string) error { return errors.New("原地更新失败") }
	pluginCalled := false
	applyPluginOpFn = func(string, string, pluginOpValue) error {
		pluginCalled = true
		return nil
	}

	client := syncTestServer(t, opsJSON)
	if _, err := accountSyncNow(context.Background(), client); err != nil {
		t.Fatalf("同步检查失败: %v", err)
	}
	res, err := accountApplyPending(context.Background(), client, nil)
	if err != nil {
		t.Fatalf("单项失败不应作为整批致命错误返回: %v", err)
	}
	if pluginCalled {
		t.Fatal("Harness 阶段失败后不应继续应用插件")
	}
	if res.Failed[opKeyHarnessVersion] == "" {
		t.Fatalf("应记录 Harness 失败原因：%+v", res.Failed)
	}
	keys := accountPendingKeys()
	if len(keys) != 2 {
		t.Fatalf("失败的 Harness 与未开始的插件都应保留待生效，实际 %v", keys)
	}
}

func TestSyncV2HarnessFailureStopsPluginGroups(t *testing.T) {
	oldCur, oldLoaded, oldErr := syncV2SettingsCur, syncV2SettingsLoaded, syncV2SettingsErr
	oldHarness, oldGroup, oldLocal := applyHarnessVersionFn, applyPluginGroupWithRetryFn, accountLocalPluginValueFn
	t.Cleanup(func() {
		syncV2SettingsCur, syncV2SettingsLoaded, syncV2SettingsErr = oldCur, oldLoaded, oldErr
		applyHarnessVersionFn, applyPluginGroupWithRetryFn, accountLocalPluginValueFn = oldHarness, oldGroup, oldLocal
	})

	appData := t.TempDir()
	t.Setenv("AppData", appData)
	if err := os.MkdirAll(filepath.Join(appData, "dsh-systray"), 0o755); err != nil {
		t.Fatal(err)
	}
	syncV2SettingsLoaded = true
	syncV2SettingsErr = ""
	syncV2SettingsCur = syncV2SettingsData{
		Baseline: map[string]json.RawMessage{},
		Pending: map[string]json.RawMessage{
			opKeyHarnessVersion: json.RawMessage(`"9.9.9-sync"`),
			"plugin:web:pkg-a":  json.RawMessage(`{"action":"install","spec":"^1.0.0","source":"npm","version":"2.0.0"}`),
		},
	}
	accountLocalPluginValueFn = func(string, string) (pluginOpValue, bool) {
		return pluginOpValue{Action: "install", Spec: "^1.0.0", Source: "npm", Version: "1.0.0"}, true
	}
	applyHarnessVersionFn = func(string) error { return errors.New("原地更新失败") }
	groupCalled := false
	applyPluginGroupWithRetryFn = func(ctx context.Context, profile string, items []pluginPendingTarget, notify func(string, float64), pct float64) error {
		groupCalled = true
		return nil
	}

	a := &App{}
	st, err := a.SyncV2SettingsApply()
	if err == nil || !strings.Contains(err.Error(), "原地更新失败") {
		t.Fatalf("应返回 Harness 阶段失败：%v", err)
	}
	if groupCalled {
		t.Fatal("Harness 阶段失败后不应继续插件组")
	}
	if st.Pending != 2 {
		t.Fatalf("失败项与未开始的插件都应保留待生效：%+v", st)
	}
}

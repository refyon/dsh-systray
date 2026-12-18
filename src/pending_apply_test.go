package main

import (
	"strings"
	"testing"
)

func resetPendingTestState(t *testing.T) {
	t.Helper()
	oldH := pendingHarnessSnapshot()
	oldFromCfg := pendingHarnessFromConfig
	oldPlugins := append([]*pluginOpTask(nil), pluginPending...)
	oldActive, oldCancel, oldHarness := pendingApplyActive.Load(), pendingApplyCancel.Load(), pendingApplyHarness.Load()
	oldPluginQueue, oldPluginActive := append([]*pluginOpTask(nil), pluginQueue...), append([]*pluginOpTask(nil), pluginActive...)
	oldWorker := pluginQWorkerOn
	pendingHarnessMu.Lock()
	pendingHarness = nil
	pendingHarnessMu.Unlock()
	pendingHarnessFromConfig = nil
	pluginQMu.Lock()
	pluginPending, pluginQueue, pluginActive, pluginQWorkerOn = nil, nil, nil, false
	pluginQMu.Unlock()
	pendingApplyActive.Store(false)
	pendingApplyCancel.Store(false)
	pendingApplyHarness.Store(false)
	t.Cleanup(func() {
		pendingHarnessSet(oldH)
		pendingHarnessFromConfig = oldFromCfg
		pluginQMu.Lock()
		pluginPending, pluginQueue, pluginActive, pluginQWorkerOn = oldPlugins, oldPluginQueue, oldPluginActive, oldWorker
		pluginQMu.Unlock()
		pendingApplyActive.Store(oldActive)
		pendingApplyCancel.Store(oldCancel)
		pendingApplyHarness.Store(oldHarness)
	})
}

func isolatePendingTestConfig(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("AppData", dir)
	t.Setenv("HOME", dir)
	t.Setenv("XDG_CONFIG_HOME", dir)
}

func TestPendingHarnessLifecycle(t *testing.T) {
	resetPendingTestState(t)
	stubDesktopPref(t, launchTargetWeb)
	mode := activePluginProfile()
	pendingHarnessSet(&pendingHarnessUpdate{Target: "0.2.0", Current: "0.1.0", Mode: mode})

	if pendingHarnessCount() != 1 {
		t.Fatalf("pendingHarnessCount = %d, want 1", pendingHarnessCount())
	}
	got := (&App{}).GetPendingHarnessUpdate()
	if got == nil || got.Target != "0.2.0" || got.ID != harnessPendingID {
		t.Fatalf("GetPendingHarnessUpdate = %+v", got)
	}
	pluginPending = []*pluginOpTask{{id: "p1", name: "p1", op: "update"}}
	if pendingChangeCount() != 2 {
		t.Fatalf("pendingChangeCount = %d, want 2", pendingChangeCount())
	}
	if pendingHarnessDropIfModeMismatch() {
		t.Fatal("同启动方式的 Harness 待应用项不应被丢弃")
	}
	stubDesktopPref(t, launchTargetDesktop)
	if !pendingHarnessDropIfModeMismatch() {
		t.Fatal("切换启动方式后旧环境的 Harness 待应用项应被丢弃")
	}
	if pendingHarnessCount() != 0 {
		t.Fatalf("pendingHarnessCount = %d, want 0", pendingHarnessCount())
	}
	pendingHarnessSet(&pendingHarnessUpdate{Target: "0.2.1", Mode: launchTargetDesktop})
	if !pendingHarnessClear() {
		t.Fatal("clear 应返回 true")
	}
	if pendingHarnessClear() {
		t.Fatal("重复 clear 应返回 false")
	}
}

func TestLoadPendingHarnessFromConfig(t *testing.T) {
	resetPendingTestState(t)
	stubDesktopPref(t, launchTargetWeb)
	pendingHarnessFromConfig = &pendingHarnessUpdate{Target: "0.3.0", Mode: launchTargetDesktop}
	if dropped := loadPendingHarnessFromConfig(); dropped != 1 {
		t.Fatalf("dropped = %d, want 1", dropped)
	}
	if pendingHarnessSnapshot() != nil {
		t.Fatal("旧环境的 Harness 待应用项不应载入")
	}
	pendingHarnessFromConfig = &pendingHarnessUpdate{Target: "0.4.0", Mode: activePluginProfile()}
	if dropped := loadPendingHarnessFromConfig(); dropped != 0 {
		t.Fatalf("dropped = %d, want 0", dropped)
	}
	if p := pendingHarnessSnapshot(); p == nil || p.Target != "0.4.0" {
		t.Fatalf("pendingHarness = %+v", p)
	}
}

func TestPendingDropProcessed(t *testing.T) {
	resetPendingTestState(t)
	a := &pluginOpTask{id: "a"}
	b := &pluginOpTask{id: "b"}
	pluginPending = []*pluginOpTask{a, b}
	if n := pluginPendingDropProcessed([]*pluginOpTask{a}); n != 1 {
		t.Fatalf("removed = %d, want 1", n)
	}
	if len(pluginPending) != 1 || pluginPending[0].id != "b" {
		t.Fatalf("pending = %+v", pluginPending)
	}
	if pluginPendingHasAnyOf([]*pluginOpTask{a}) {
		t.Fatal("已处理的项不应还在待应用列表里")
	}
	if !pluginPendingHasAnyOf([]*pluginOpTask{b}) {
		t.Fatal("未处理的项应仍在待应用列表里")
	}
}

func TestPluginBatchDrainStopsOnCancel(t *testing.T) {
	resetPendingTestState(t)
	a := &pluginOpTask{id: "a"}
	b := &pluginOpTask{id: "b"}
	pluginQMu.Lock()
	pluginQueue = []*pluginOpTask{a, b}
	pluginPending = []*pluginOpTask{a, b}
	pluginQWorkerOn = true
	pluginQMu.Unlock()
	pendingApplyCancel.Store(true)

	tasks, splash, paused := pluginBatchDrain()
	if len(tasks) != 0 || splash != nil || paused {
		t.Fatalf("cancel before start: tasks=%d splash=%v paused=%v", len(tasks), splash != nil, paused)
	}
	pluginQMu.Lock()
	q := len(pluginQueue)
	p := len(pluginPending)
	pluginQMu.Unlock()
	if q != 0 {
		t.Fatalf("取消后未开始的任务不应继续排队执行：queue=%d", q)
	}
	if p != 2 {
		t.Fatalf("取消后未开始的任务应留在待应用：pending=%d", p)
	}
}

func TestRunPendingApplyOrderAndCancel(t *testing.T) {
	oldRunH, oldRunP, oldNotify := pendingRunHarnessPhaseFn, pendingRunPluginBatchFn, pendingNotifyUser
	t.Cleanup(func() {
		pendingRunHarnessPhaseFn, pendingRunPluginBatchFn, pendingNotifyUser = oldRunH, oldRunP, oldNotify
	})

	t.Run("harness first", func(t *testing.T) {
		resetPendingTestState(t)
		stubDesktopPref(t, launchTargetWeb)
		isolatePendingTestConfig(t)
		var calls []string
		pendingHarnessSet(&pendingHarnessUpdate{Target: "0.2.0", Current: "0.1.0", Mode: activePluginProfile()})
		tasks := []*pluginOpTask{{id: "p1", name: "p1", op: "update"}}
		pluginPending = tasks
		pendingApplyActive.Store(true)
		pendingRunHarnessPhaseFn = func(h *pendingHarnessUpdate) (*SplashState, bool, string, bool) {
			calls = append(calls, "harness")
			return nil, true, "Harness updated", false
		}
		pendingRunPluginBatchFn = func(ps []*pluginOpTask) {
			calls = append(calls, "plugins")
			pluginPendingDropProcessed(ps)
			pendingApplyPluginSummary.Store("Plugins updated")
		}
		pendingNotifyUser = func(msg string) { calls = append(calls, "notify:"+msg) }

		runPendingApply(pendingHarnessSnapshot(), tasks)

		if len(calls) < 3 || calls[0] != "harness" || calls[1] != "plugins" {
			t.Fatalf("order = %v, want harness then plugins", calls)
		}
		if !strings.Contains(calls[2], "Harness updated") || !strings.Contains(calls[2], "Plugins updated") {
			t.Fatalf("final message = %q", calls[2])
		}
		if pendingHarnessCount() != 0 || len(pluginPending) != 0 {
			t.Fatalf("pending should be cleared: harness=%d plugins=%d", pendingHarnessCount(), len(pluginPending))
		}
		if pendingApplyActive.Load() || pendingApplyCancel.Load() {
			t.Fatal("apply flags should be reset")
		}
	})

	t.Run("harness failure stops plugins", func(t *testing.T) {
		resetPendingTestState(t)
		stubDesktopPref(t, launchTargetWeb)
		isolatePendingTestConfig(t)
		var calls []string
		pendingHarnessSet(&pendingHarnessUpdate{Target: "0.2.0", Mode: activePluginProfile()})
		tasks := []*pluginOpTask{{id: "p1", name: "p1", op: "update"}}
		pluginPending = tasks
		pendingApplyActive.Store(true)
		pendingRunHarnessPhaseFn = func(h *pendingHarnessUpdate) (*SplashState, bool, string, bool) {
			calls = append(calls, "harness")
			return nil, false, "boom", false
		}
		pendingRunPluginBatchFn = func(ps []*pluginOpTask) {
			calls = append(calls, "plugins")
		}
		pendingNotifyUser = func(msg string) { calls = append(calls, "notify:"+msg) }

		runPendingApply(pendingHarnessSnapshot(), tasks)

		if len(calls) != 2 || calls[0] != "harness" || calls[1] != "notify:boom" {
			t.Fatalf("calls = %v, want harness then notify only", calls)
		}
		if pendingHarnessCount() != 1 {
			t.Fatal("失败的 Harness 待应用项应保留")
		}
		if len(pluginPending) != 1 {
			t.Fatal("Harness 失败后插件待应用项应保持不变")
		}
	})

	t.Run("cancel after harness keeps plugins pending", func(t *testing.T) {
		resetPendingTestState(t)
		stubDesktopPref(t, launchTargetWeb)
		isolatePendingTestConfig(t)
		var calls []string
		pendingHarnessSet(&pendingHarnessUpdate{Target: "0.2.0", Mode: activePluginProfile()})
		tasks := []*pluginOpTask{{id: "p1", name: "p1", op: "update"}}
		pluginPending = tasks
		pendingApplyActive.Store(true)
		pendingRunHarnessPhaseFn = func(h *pendingHarnessUpdate) (*SplashState, bool, string, bool) {
			calls = append(calls, "harness")
			pendingApplyCancel.Store(true)
			return nil, true, "Harness updated", false
		}
		pendingRunPluginBatchFn = func(ps []*pluginOpTask) {
			calls = append(calls, "plugins")
		}
		pendingNotifyUser = func(msg string) { calls = append(calls, "notify:"+msg) }

		runPendingApply(pendingHarnessSnapshot(), tasks)

		if len(calls) != 2 || calls[0] != "harness" || !strings.Contains(calls[1], "已取消") {
			t.Fatalf("calls = %v, want harness then cancel notice", calls)
		}
		if pendingHarnessCount() != 0 {
			t.Fatal("已完成的 Harness 项应移出待应用")
		}
		if len(pluginPending) != 1 {
			t.Fatal("取消后未开始的插件项应留在待应用")
		}
	})

	t.Run("pending busy rejects start", func(t *testing.T) {
		resetPendingTestState(t)
		pendingApplyActive.Store(true)
		if ok, why := pendingApplyStart(); ok || why == "" {
			t.Fatalf("pendingApplyStart = (%v,%q), want rejected", ok, why)
		}
	})
}

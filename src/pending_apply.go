package main

import (
	"fmt"
	"strings"
	"sync"
	"sync/atomic"

	wruntime "github.com/wailsapp/wails/v2/pkg/runtime"
)

// ==================== 待应用：Harness + 插件 ====================
// 检查更新后把可更新项登记进待应用；「立即应用」按 Harness → 插件的顺序执行。
// 取消在当前条目结束后生效：已升级项保留，未开始项留在待应用。

const harnessPendingID = "harness"

// pendingHarnessUpdate Harness 待应用更新（随 config.json 跨托盘重启保留）。
type pendingHarnessUpdate struct {
	Target  string `json:"target"`            // 检查到的目标版本（仅展示；应用时重新检查）
	Current string `json:"current,omitempty"` // 登记时的当前版本
	Mode    string `json:"mode"`              // web | desktop
	Source  string `json:"source,omitempty"`  // desktop：official | unofficial
}

// PendingHarnessUpdate 前端展示用。
type PendingHarnessUpdate struct {
	ID      string `json:"id"`
	Target  string `json:"target"`
	Current string `json:"current,omitempty"`
	Mode    string `json:"mode"`
}

var (
	pendingHarnessMu         sync.Mutex
	pendingHarness           *pendingHarnessUpdate
	pendingHarnessFromConfig *pendingHarnessUpdate

	pendingApplyActive   atomic.Bool // 统一应用流程进行中（含 Harness 阶段）
	pendingApplyCancel   atomic.Bool // 已请求取消：在当前条目结束后停止
	pendingApplyHarness  atomic.Bool // Harness 阶段由统一应用接管收尾
	pendingHarnessFinish struct {
		mu     sync.Mutex
		got    bool
		ok     bool
		msg    string
		note   string
		splash *SplashState
	}

	pendingApplyPluginSummary atomic.Value // string：批末汇总（由统一应用统一弹窗）

	// 测试可替换的收尾/阶段函数
	pendingRunHarnessPhaseFn = runPendingHarnessPhase
	pendingRunPluginBatchFn  = pluginBatchRunPending
	pendingNotifyUser        = func(msg string) { go showMessageBox(msg, appName) }
)

func pendingHarnessSnapshot() *pendingHarnessUpdate {
	pendingHarnessMu.Lock()
	defer pendingHarnessMu.Unlock()
	if pendingHarness == nil {
		return nil
	}
	cp := *pendingHarness
	return &cp
}

func pendingHarnessForConfig() *pendingHarnessUpdate { return pendingHarnessSnapshot() }

func pendingHarnessCount() int {
	pendingHarnessMu.Lock()
	defer pendingHarnessMu.Unlock()
	if pendingHarness == nil || (pendingHarness.Mode != "" && pendingHarness.Mode != activePluginProfile()) {
		return 0
	}
	return 1
}

func pendingHarnessClear() bool {
	pendingHarnessMu.Lock()
	defer pendingHarnessMu.Unlock()
	if pendingHarness == nil {
		return false
	}
	pendingHarness = nil
	return true
}

func pendingHarnessSet(p *pendingHarnessUpdate) {
	var cp *pendingHarnessUpdate
	if p != nil {
		v := *p
		cp = &v
	}
	pendingHarnessMu.Lock()
	pendingHarness = cp
	pendingHarnessMu.Unlock()
}

// pendingHarnessDropIfModeMismatch 启动方式切换后，旧环境的 Harness 待应用项不再适用。
func pendingHarnessDropIfModeMismatch() bool {
	pendingHarnessMu.Lock()
	defer pendingHarnessMu.Unlock()
	if pendingHarness != nil && pendingHarness.Mode != "" && pendingHarness.Mode != activePluginProfile() {
		pendingHarness = nil
		return true
	}
	return false
}

// pendingChangeCount 待应用变更总数（Harness + 插件）。
func pendingChangeCount() int {
	pluginQMu.Lock()
	n := len(pluginPending)
	pluginQMu.Unlock()
	return n + pendingHarnessCount()
}

// GetPendingHarnessUpdate 返回当前待应用的 Harness 更新（无则 nil）。
func (a *App) GetPendingHarnessUpdate() *PendingHarnessUpdate {
	if shotMode {
		return nil
	}
	p := pendingHarnessSnapshot()
	if p == nil || (p.Mode != "" && p.Mode != activePluginProfile()) {
		return nil
	}
	return &PendingHarnessUpdate{ID: harnessPendingID, Target: p.Target, Current: p.Current, Mode: p.Mode}
}

// StageHarnessUpdate 把 Harness 更新登记为待应用（不执行）；返回空串表示成功，否则为原因。
// source：desktop 下为 official | unofficial，其余留空。
func (a *App) StageHarnessUpdate(source string) string {
	if shotMode {
		return ""
	}
	if pendingApplyActive.Load() {
		return T("正在应用待应用变更，请稍后再试。")
	}
	if harnessOpBusy.Load() || pluginBatchRunning() || importRestoreRunning() {
		return T("正在更新，请等待完成后再试。")
	}
	if launchTargetIsDesktop() {
		info := desktopApp()
		if !info.Installed {
			return T("未检测到官方桌面端，无法更新。")
		}
		official, officialErr, unofficial, unofficialErr := resolveDesktopCandidates(info)
		src := strings.ToLower(strings.TrimSpace(source))
		if src != "unofficial" {
			src = "official"
		}
		var chosen desktopCandidate
		if src == "unofficial" {
			if unofficialErr != nil || !unofficial.usable() {
				return T("第三方桌面端更新信息不可用。")
			}
			chosen = unofficial
		} else {
			if officialErr != nil || !official.usable() {
				return T("官方桌面端更新信息不可用，无法回退到官方版本。")
			}
			chosen = official
		}
		if !isNewerVersion(chosen.version(), info.Version) {
			return T("已是最新版本")
		}
		pendingHarnessSet(&pendingHarnessUpdate{Target: chosen.version(), Current: info.Version, Mode: launchTargetDesktop, Source: src})
	} else {
		latest, cur, newer, note := queryHarnessUpdate()
		if latest == "" {
			if note != "" {
				return note
			}
			return T("无法获取 DeepSeek Harness 最新版本，请检查网络后重试。")
		}
		if !newer {
			return T("已是最新版本")
		}
		pendingHarnessSet(&pendingHarnessUpdate{Target: latest, Current: cur, Mode: accountPluginProfile})
	}
	saveCurrentConfig()
	p := pendingHarnessSnapshot()
	logUI("登记待应用变更", fmt.Sprintf("Harness（更新到 %s）", orDash(p.Target)))
	emitPluginPendingChanged()
	if appCtx != nil {
		wruntime.EventsEmit(appCtx, "plugins:changed", nil)
	}
	return ""
}

// DiscardPendingHarnessUpdate 撤销 Harness 待应用项。
func (a *App) DiscardPendingHarnessUpdate() bool {
	if shotMode || pendingApplyActive.Load() || pluginBatchRunning() || harnessOpBusy.Load() {
		return false
	}
	if !pendingHarnessClear() {
		return false
	}
	saveCurrentConfig()
	logUI("撤销待应用变更", harnessPendingID)
	emitPluginPendingChanged()
	if appCtx != nil {
		wruntime.EventsEmit(appCtx, "plugins:changed", nil)
	}
	return true
}

// loadPendingHarnessFromConfig 启动时载入 Harness 待应用项；已失效返回 1（由调用方回写配置）。
func loadPendingHarnessFromConfig() int {
	p := pendingHarnessFromConfig
	pendingHarnessFromConfig = nil
	if p == nil {
		return 0
	}
	if strings.TrimSpace(p.Target) == "" || (p.Mode != "" && p.Mode != activePluginProfile()) {
		return 1
	}
	if p.Mode == "" {
		p.Mode = activePluginProfile()
	}
	pendingHarnessSet(p)
	logUI("载入待应用变更", fmt.Sprintf("Harness（上次运行登记，尚未生效）"))
	return 0
}

// pendingApplyStart 受理「立即应用」：按 Harness → 插件的顺序异步执行全部待应用项。
func pendingApplyStart() (bool, string) {
	if pendingApplyActive.Load() {
		return false, T("正在应用待应用变更，请稍后再试。")
	}
	if importRestoreRunning() || importRestoreHealing() {
		return false, T("正在恢复导入内容，请等待完成后再操作。")
	}
	if harnessOpBusy.Load() || pluginBatchRunning() {
		return false, T("正在更新，请等待完成后再操作。")
	}
	h := pendingHarnessSnapshot()
	pluginQMu.Lock()
	plugins := append([]*pluginOpTask(nil), pluginPending...)
	pluginQMu.Unlock()
	if h == nil && len(plugins) == 0 {
		return false, ""
	}
	pendingApplyCancel.Store(false)
	pendingApplyActive.Store(true)
	openUpdateCheckFlow()
	if appCtx != nil {
		wruntime.WindowShow(appCtx)
		ensureMainWindowForeground()
	}
	setSplashPhase("update")
	go runPendingApply(h, plugins)
	return true, ""
}

func joinPendingMessages(parts ...string) string {
	var out []string
	for _, p := range parts {
		if strings.TrimSpace(p) != "" {
			out = append(out, p)
		}
	}
	return strings.Join(out, "\n\n")
}

func runPendingApply(h *pendingHarnessUpdate, plugins []*pluginOpTask) {
	defer func() {
		pendingApplyHarness.Store(false)
		pendingApplyActive.Store(false)
		pendingApplyCancel.Store(false)
		closeUpdateCheckFlow()
		emitPluginPendingChanged()
		if appCtx != nil {
			wruntime.EventsEmit(appCtx, "plugins:changed", nil)
		}
	}()

	var harnessMsg string
	var harnessSplash *SplashState
	if h != nil && h.Mode != "" && h.Mode != activePluginProfile() {
		pendingHarnessClear()
		saveCurrentConfig()
		h = nil
	}
	if h != nil {
		splash, ok, msg, obsolete := pendingRunHarnessPhaseFn(h)
		harnessSplash = splash
		if obsolete {
			pendingHarnessClear()
			saveCurrentConfig()
			emitPluginPendingChanged()
		}
		if !ok {
			if splash != nil {
				splash.Close()
			}
			emitUpdateDone(false, false, "")
			if msg != "" {
				pendingNotifyUser(msg)
			}
			return
		}
		if !obsolete {
			pendingHarnessClear()
			saveCurrentConfig()
			emitPluginPendingChanged()
		}
		harnessMsg = msg
		if pendingApplyCancel.Load() || len(plugins) == 0 {
			if splash != nil {
				splash.Close()
			}
			canceled := pendingApplyCancel.Load() && len(plugins) > 0
			emitUpdateDone(true, canceled, "")
			if canceled {
				harnessMsg = joinPendingMessages(harnessMsg, T("已取消，剩余项保留在待应用。"))
			}
			if harnessMsg != "" {
				pendingNotifyUser(harnessMsg)
			}
			return
		}
		// Harness 阶段自己的进度视图保持打开，交由插件批处理的进度窗口收尾
	}

	if pendingApplyCancel.Load() || len(plugins) == 0 {
		canceled := pendingApplyCancel.Load() && len(plugins) > 0
		emitUpdateDone(true, canceled, "")
		if canceled {
			pendingNotifyUser(T("已取消，剩余项保留在待应用。"))
		}
		return
	}

	pendingApplyPluginSummary.Store("")
	pendingRunPluginBatchFn(plugins)
	if harnessSplash != nil && splashActive.Load() {
		// 插件阶段没有自己的进度窗口（如只有记录类变更）时，补关 Harness 的进度视图
		harnessSplash.Close()
	}
	summary, _ := pendingApplyPluginSummary.Load().(string)
	canceled := pendingApplyCancel.Load() && pluginPendingHasAnyOf(plugins)
	emitUpdateDone(true, canceled, "")
	finalMsg := joinPendingMessages(harnessMsg, summary)
	if canceled {
		finalMsg = joinPendingMessages(finalMsg, T("已取消，剩余项保留在待应用。"))
	}
	if finalMsg != "" {
		pendingNotifyUser(finalMsg)
	}
}

// runPendingHarnessPhase 执行 Harness 阶段（原流程不变），返回是否成功/是否已无需更新及展示文案。
func runPendingHarnessPhase(h *pendingHarnessUpdate) (splash *SplashState, ok bool, msg string, obsolete bool) {
	pendingHarnessFinish.mu.Lock()
	pendingHarnessFinish.got, pendingHarnessFinish.ok = false, false
	pendingHarnessFinish.msg, pendingHarnessFinish.note, pendingHarnessFinish.splash = "", "", nil
	pendingHarnessFinish.mu.Unlock()
	pendingApplyHarness.Store(true)
	defer pendingApplyHarness.Store(false)

	if h.Mode == launchTargetDesktop {
		info := desktopApp()
		if !info.Installed {
			return nil, false, T("未检测到官方桌面端，无法更新。"), false
		}
		official, officialErr, unofficial, unofficialErr := resolveDesktopCandidates(info)
		src := strings.ToLower(strings.TrimSpace(h.Source))
		if src != "unofficial" {
			src = "official"
		}
		var chosen desktopCandidate
		if src == "unofficial" {
			if unofficialErr != nil || !unofficial.usable() {
				return nil, false, T("第三方桌面端更新信息不可用。"), false
			}
			chosen = unofficial
		} else {
			if officialErr != nil || !official.usable() {
				return nil, false, T("官方桌面端更新信息不可用，无法回退到官方版本。"), false
			}
			chosen = official
		}
		if !isNewerVersion(chosen.version(), info.Version) {
			return nil, true, "", true
		}
		runDesktopAppUpdate(info, chosen.feed, chosen.installerURL, chosen.hasSum, true)
	} else {
		latest, _, newer, note := queryHarnessUpdate()
		if latest == "" {
			if note != "" {
				return nil, true, "", true
			}
			return nil, false, T("无法获取 DeepSeek Harness 最新版本，请检查网络后重试。"), false
		}
		if !newer {
			return nil, true, "", true
		}
		runHarnessUpdate(latest)
	}

	pendingHarnessFinish.mu.Lock()
	got, ok, msg := pendingHarnessFinish.got, pendingHarnessFinish.ok, pendingHarnessFinish.msg
	splash = pendingHarnessFinish.splash
	pendingHarnessFinish.mu.Unlock()
	if !got {
		return nil, false, T("更新未完成。"), false
	}
	return splash, ok, msg, false
}

// pendingHarnessRecordFinish 统一应用期间接管 Harness 更新的收尾（不关进度、不弹窗、不切回设置页）。
func pendingHarnessRecordFinish(splash *SplashState, msg string, ok bool, note string) {
	pendingHarnessFinish.mu.Lock()
	pendingHarnessFinish.got = true
	pendingHarnessFinish.ok = ok
	pendingHarnessFinish.msg = msg
	pendingHarnessFinish.note = note
	pendingHarnessFinish.splash = splash
	pendingHarnessFinish.mu.Unlock()
}

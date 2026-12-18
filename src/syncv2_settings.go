package main

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"dsh-systray/internal/cloudsync"
	"dsh-systray/internal/syncv2"
)

type SyncV2SettingsStatus struct {
	Pending    int    `json:"pending"`
	Starting   bool   `json:"starting"`
	Syncing    bool   `json:"syncing"`
	Applying   bool   `json:"applying"`
	LastSyncAt int64  `json:"lastSyncAt"`
	Error      string `json:"error"`
}

type syncV2SettingsData struct {
	Version     int                        `json:"version"`
	AccountID   string                     `json:"accountId,omitempty"`
	Backend     string                     `json:"backend,omitempty"`
	Initialized bool                       `json:"initialized"`
	Baseline    map[string]json.RawMessage `json:"baseline,omitempty"`
	Seen        map[string]string          `json:"seen,omitempty"`
	Pending     map[string]json.RawMessage `json:"pending,omitempty"`
	LastSyncAt  int64                      `json:"lastSyncAt,omitempty"`
}

var (
	syncV2SettingsMu            sync.Mutex
	syncV2SettingsCur           syncV2SettingsData
	syncV2SettingsLoaded        bool
	syncV2SettingsSyncing       bool
	syncV2SettingsApplying      bool
	syncV2SettingsErr           string
	applyPluginGroupWithRetryFn = applyPluginGroupWithRetry
)

func syncV2SettingsPath() string {
	p := configFilePath()
	if p == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(p), "syncv2-settings.json")
}

func loadSyncV2SettingsLocked() {
	if syncV2SettingsLoaded {
		return
	}
	syncV2SettingsLoaded = true
	syncV2SettingsCur = syncV2SettingsData{
		Version:  1,
		Baseline: map[string]json.RawMessage{},
		Seen:     map[string]string{},
		Pending:  map[string]json.RawMessage{},
	}
	p := syncV2SettingsPath()
	if p == "" {
		return
	}
	data, err := os.ReadFile(p)
	if os.IsNotExist(err) {
		return
	}
	if err != nil {
		syncV2SettingsErr = err.Error()
		return
	}
	var st syncV2SettingsData
	if err := json.Unmarshal(data, &st); err != nil {
		syncV2SettingsErr = err.Error()
		return
	}
	if st.Baseline == nil {
		st.Baseline = map[string]json.RawMessage{}
	}
	if st.Seen == nil {
		st.Seen = map[string]string{}
	}
	if st.Pending == nil {
		st.Pending = map[string]json.RawMessage{}
	}
	syncV2SettingsCur = st
}

func saveSyncV2SettingsLocked() error {
	p := syncV2SettingsPath()
	if p == "" {
		return errors.New("cannot resolve syncv2 settings path")
	}
	data, err := json.MarshalIndent(syncV2SettingsCur, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	return os.WriteFile(p, data, 0o600)
}

func syncV2SettingsOnAccountSwitch(userID, backend string) {
	if userID == "" {
		return
	}
	syncV2SettingsMu.Lock()
	defer syncV2SettingsMu.Unlock()
	loadSyncV2SettingsLocked()
	if syncV2SettingsCur.AccountID == userID && syncV2SettingsCur.Backend == backend {
		return
	}
	syncV2SettingsCur.AccountID = userID
	syncV2SettingsCur.Backend = backend
	syncV2SettingsCur.Initialized = false
	syncV2SettingsCur.Baseline = map[string]json.RawMessage{}
	syncV2SettingsCur.Seen = map[string]string{}
	syncV2SettingsCur.Pending = map[string]json.RawMessage{}
	syncV2SettingsCur.LastSyncAt = 0
	if err := saveSyncV2SettingsLocked(); err != nil {
		syncV2SettingsErr = err.Error()
	}
}

func syncV2SettingsKeyApplicable(key string) bool {
	if !strings.HasPrefix(key, "plugin:") {
		return true
	}
	profile, _, ok := splitPluginKey(key)
	if !ok {
		return true
	}
	if pluginProfileAvailable(profile) {
		return true
	}
	logPluginProfileSkipped(key, profile)
	return false
}

func syncV2PruneUnavailablePendingLocked() {
	changed := false
	for key := range syncV2SettingsCur.Pending {
		if !syncV2SettingsKeyApplicable(key) {
			delete(syncV2SettingsCur.Pending, key)
			changed = true
		}
	}
	if changed {
		_ = saveSyncV2SettingsLocked()
	}
}

// syncV2PluginTargetSatisfied 远端插件目标是否已由本机满足（只剩依赖声明的写法差异，
// 如 ^1.9.107 与 1.9.107）。remove 记录不在此判定：删除墓碑要按安装时间决定归属。
func syncV2PluginTargetSatisfied(key string, value json.RawMessage) bool {
	if _, _, ok := splitPluginKey(key); !ok {
		return false
	}
	var v pluginOpValue
	if json.Unmarshal(value, &v) != nil || v.Action == "remove" {
		return false
	}
	return accountKeyTargetSatisfied(key, value)
}

// syncV2BaselineAfterSkip 跳过应用后写入的基线：优先本机实际值，读不到才退回目标值。
func syncV2BaselineAfterSkip(key string, target json.RawMessage, local map[string]json.RawMessage) json.RawMessage {
	if lv, ok := local[key]; ok {
		return lv
	}
	return target
}

func (a *App) SyncV2SettingsStatus() SyncV2SettingsStatus {
	syncV2SettingsMu.Lock()
	defer syncV2SettingsMu.Unlock()
	loadSyncV2SettingsLocked()
	syncV2PruneUnavailablePendingLocked()
	return SyncV2SettingsStatus{
		Pending:    len(syncV2SettingsCur.Pending),
		Starting:   syncV2StartupPending.Load(),
		Syncing:    syncV2SettingsSyncing,
		Applying:   syncV2SettingsApplying,
		LastSyncAt: syncV2SettingsCur.LastSyncAt,
		Error:      syncV2SettingsErr,
	}
}

// SyncV2SettingsSyncNow 上传本地改动、拉取远端改动到待应用集合；不自动应用。
func (a *App) SyncV2SettingsSyncNow() (SyncV2SettingsStatus, error) {
	syncV2Mu.Lock()
	mgr, err := a.syncV2ManagerLocked()
	syncV2Mu.Unlock()
	if err != nil {
		return a.SyncV2SettingsStatus(), err
	}
	settings, err := mgr.Settings(context.Background())
	if err != nil {
		return a.SyncV2SettingsStatus(), err
	}

	syncV2SettingsMu.Lock()
	defer syncV2SettingsMu.Unlock()
	loadSyncV2SettingsLocked()
	if syncV2SettingsSyncing || syncV2SettingsApplying {
		return a.syncV2SettingsStatusLocked(), nil
	}
	syncV2SettingsSyncing = true
	defer func() { syncV2SettingsSyncing = false }()
	return a.syncV2SettingsSyncLocked(settings)
}

func (a *App) syncV2SettingsSyncLocked(settings *cloudsync.SettingsStore) (SyncV2SettingsStatus, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	local := collectSyncV2LocalValues()
	// 本机已满足的待生效项自动清除：升级前遗留的写法差异项不必再等用户点一次「重启生效」。
	for key, value := range syncV2SettingsCur.Pending {
		if syncV2PluginTargetSatisfied(key, value) {
			delete(syncV2SettingsCur.Pending, key)
			logInfo("syncv2", "待生效目标已由本机满足，自动清除：%s", key)
		}
	}
	records, err := settings.ReadMerged(ctx)
	if err != nil {
		syncV2SettingsErr = err.Error()
		return a.syncV2SettingsStatusLocked(), err
	}
	remote := make(map[string]cloudsync.SettingRecord, len(records))
	for _, rec := range records {
		remote[rec.Key] = rec
	}
	plan := syncv2.PlanSettings(local, syncV2SettingsCur.Baseline, remote, syncV2SettingsCur.Seen, syncV2SettingsCur.Initialized)
	for _, up := range plan.Uploads {
		if _, err := settings.Put(ctx, up.Key, up.Value); err != nil {
			syncV2SettingsErr = err.Error()
			return a.syncV2SettingsStatusLocked(), err
		}
		delete(syncV2SettingsCur.Pending, up.Key)
	}
	for _, p := range plan.Pending {
		if !syncV2SettingsKeyApplicable(p.Key) {
			continue
		}
		// 远端只是写法差异（如 ^1.9.107 与 1.9.107）且本机已满足：静默吸收，不入队也不回写。
		// 否则两台机器会把对方的写法当成新改动，点「重启生效」也永远清不完（2026-12-12 现场）。
		if syncV2PluginTargetSatisfied(p.Key, p.Value) {
			delete(syncV2SettingsCur.Pending, p.Key)
			logInfo("syncv2", "本机已满足远端目标，忽略写法差异：%s", p.Key)
			continue
		}
		syncV2SettingsCur.Pending[p.Key] = p.Value
	}
	syncV2PruneUnavailablePendingLocked()
	syncV2SettingsCur.Seen = plan.Seen
	syncV2SettingsCur.Baseline = local
	syncV2SettingsCur.Initialized = true
	syncV2SettingsCur.LastSyncAt = time.Now().Unix()
	if err := saveSyncV2SettingsLocked(); err != nil {
		syncV2SettingsErr = err.Error()
		return a.syncV2SettingsStatusLocked(), err
	}
	syncV2SettingsErr = ""
	return a.syncV2SettingsStatusLocked(), nil
}

// SyncV2SettingsApply 应用待生效设置（可能触发 Harness 换版/插件安装，耗时较长）。
func (a *App) SyncV2SettingsApply() (SyncV2SettingsStatus, error) {
	syncV2SettingsMu.Lock()
	defer syncV2SettingsMu.Unlock()
	loadSyncV2SettingsLocked()
	if syncV2SettingsApplying || syncV2SettingsSyncing {
		return a.syncV2SettingsStatusLocked(), nil
	}
	if len(syncV2SettingsCur.Pending) == 0 {
		return a.syncV2SettingsStatusLocked(), nil
	}
	syncV2SettingsApplying = true
	defer func() { syncV2SettingsApplying = false }()
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Minute)
	defer cancel()

	splash := startSplash(T("正在应用设置改动…"))
	setSplashPhase("apply") // 前端据此显示进度视图（v2 应用不支持中途取消，故不带取消按钮）
	splash.KeepWindow = true
	harnessOpBusy.Store(true)
	defer func() {
		harnessOpBusy.Store(false)
		splash.Close()
		setSplashPhaseQuiet("startup")
	}()

	keys := make([]string, 0, len(syncV2SettingsCur.Pending))
	for key := range syncV2SettingsCur.Pending {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool {
		oi, oj := accountApplyOrder(keys[i]), accountApplyOrder(keys[j])
		if oi != oj {
			return oi < oj
		}
		return keys[i] < keys[j]
	})
	localValues := collectSyncV2LocalValues()
	// 插件变更按 profile 聚合：一次 pnpm add + 一次停服/重启校验（逐键应用会把重启次数放大到条目数）；
	// 卸载与坏值仍走单键路径（卸载要连同激活清单一起处理）。
	var others []string
	var groupOrder []string
	groups := map[string][]pluginPendingTarget{}
	for _, key := range keys {
		if !syncV2SettingsKeyApplicable(key) {
			delete(syncV2SettingsCur.Pending, key)
			continue
		}
		value := syncV2SettingsCur.Pending[key]
		// 本机已满足目标值时不重装：账号记录里的 spec 可能只是另一台机器的写法
		// （如自建中转地址），照搬会因缺少该 host 凭据失败且永远清不掉待生效。
		if accountKeyTargetSatisfied(key, value) {
			logInfo("syncv2", "本机已满足同步目标，跳过应用：%s", key)
			delete(syncV2SettingsCur.Pending, key)
			// 基线记本机实际值而不是远端写法：否则下一轮同步会把本机写法当成新改动回传，
			// 对另一台设备就是一次远端更新，两边反复互相提示（2026-12-12 现场）。
			syncV2SettingsCur.Baseline[key] = syncV2BaselineAfterSkip(key, value, localValues)
			continue
		}
		profile, name, isPlugin := splitPluginKey(key)
		if !isPlugin {
			others = append(others, key)
			continue
		}
		var v pluginOpValue
		if json.Unmarshal(value, &v) != nil || v.Action == "remove" {
			others = append(others, key)
			continue
		}
		if _, ok := groups[profile]; !ok {
			groupOrder = append(groupOrder, profile)
		}
		groups[profile] = append(groups[profile], pluginPendingTarget{Key: key, Name: name, Value: v, Raw: value})
	}

	total := len(others) + len(groupOrder)
	step := 0
	var failed []string
	abortForHarness := false
	for _, key := range others {
		step++
		value := syncV2SettingsCur.Pending[key]
		splash.Update(TF("正在应用同步改动（%d/%d）：%s", step, total, accountApplyLabel(key)), float64(step)/float64(total+1))
		if err := applyKeyTargetWithRetry(ctx, key, value, func(string, float64) {}, 0); err != nil {
			failed = append(failed, accountApplyLabel(key)+"："+err.Error())
			if key == opKeyHarnessVersion {
				abortForHarness = true
				break
			}
			continue
		}
		delete(syncV2SettingsCur.Pending, key)
		syncV2SettingsCur.Baseline[key] = value
	}
	for _, profile := range groupOrder {
		if abortForHarness {
			break
		}
		items := groups[profile]
		step++
		splash.Update(TF("正在应用同步改动（%d/%d）：%s", step, total, pluginGroupLabel(profile, items)), float64(step)/float64(total+1))
		if err := applyPluginGroupWithRetryFn(ctx, profile, items, func(string, float64) {}, 0); err != nil {
			for _, it := range items {
				failed = append(failed, pluginGroupLabel(profile, []pluginPendingTarget{it})+"："+err.Error())
			}
			continue
		}
		for _, it := range items {
			delete(syncV2SettingsCur.Pending, it.Key)
			syncV2SettingsCur.Baseline[it.Key] = it.Raw
		}
	}
	if err := saveSyncV2SettingsLocked(); err != nil {
		syncV2SettingsErr = err.Error()
		return a.syncV2SettingsStatusLocked(), err
	}
	if len(failed) > 0 {
		syncV2SettingsErr = "应用失败：" + failed[0]
		return a.syncV2SettingsStatusLocked(), errors.New(syncV2SettingsErr)
	}
	syncV2SettingsErr = ""
	return a.syncV2SettingsStatusLocked(), nil
}

func (a *App) syncV2SettingsStatusLocked() SyncV2SettingsStatus {
	return SyncV2SettingsStatus{
		Pending:    len(syncV2SettingsCur.Pending),
		Starting:   syncV2StartupPending.Load(),
		Syncing:    syncV2SettingsSyncing,
		Applying:   syncV2SettingsApplying,
		LastSyncAt: syncV2SettingsCur.LastSyncAt,
		Error:      syncV2SettingsErr,
	}
}

func collectSyncV2LocalValues() map[string]json.RawMessage {
	out := map[string]json.RawMessage{}
	for _, op := range collectBaselineOps() {
		if accountSyncKeySupported(op.Key) {
			out[op.Key] = op.Value
		}
	}
	return out
}

func syncV2SettingsBackgroundOnce() {
	syncV2Mu.Lock()
	mgr := syncV2Mgr
	syncV2Mu.Unlock()
	if mgr == nil || !mgr.Status().LoggedIn {
		return
	}
	if _, err := (&App{}).SyncV2SettingsSyncNow(); err != nil {
		log.Printf("[syncv2] 设置同步失败: %v", err)
	}
}

func startSyncV2SettingsBackground(ctx context.Context) {
	go func() {
		ticker := time.NewTicker(20 * time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				syncV2SettingsBackgroundOnce()
			}
		}
	}()
}

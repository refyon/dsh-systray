package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	wruntime "github.com/wailsapp/wails/v2/pkg/runtime"
)

// app Wails 绑定实例（main.go 的 Bind 列表引用）。
var app = &App{}

// App 暴露给前端的全部后端能力（Wails Bindings）。
type App struct{}

// ==================== 截图模式脱敏 ====================

// shotMode 截图/演示模式：DSH_SYSTRAY_SHOT_PAGE 非空时启用，
// 避免截图泄露真实路径、用户名、版本构建信息（技术栈）。
var shotMode = os.Getenv("DSH_SYSTRAY_SHOT_PAGE") != ""

// shotHelpWarn 预览/截图模式：强制帮助页呈现「拿不到带令牌链接」的警告态
// （DSH_SYSTRAY_SHOT_HELP=warn）。该状态真实环境里要求服务不是由本程序拉起，截图无法自然复现。
var shotHelpWarn = os.Getenv("DSH_SYSTRAY_SHOT_HELP") == "warn"

// sanitizeShotPath 脱敏单个路径（用户目录前缀 → C:\Users\demo）。
func sanitizeShotPath(p string) string {
	if !shotMode || p == "" {
		return p
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return p
	}
	return strings.ReplaceAll(p, home, filepath.Join("C:", "Users", "demo"))
}

// sanitizeShotVersion 脱敏版本号：去掉 "-wails"/"-dev" 等构建后缀，避免透露技术栈。
func sanitizeShotVersion(v string) string {
	if !shotMode || v == "" {
		return v
	}
	if i := strings.Index(v, "-"); i > 0 {
		return v[:i]
	}
	return v
}

// sanitizeShotHarnessDir 常规页 Harness 目录：截图模式固定显示脱敏后的 .dsh 数据目录（不暴露真实位置）。
func sanitizeShotHarnessDir() string {
	if runtime.GOOS == "darwin" {
		return "/Users/demo/.dsh"
	}
	return `C:\Users\demo\.dsh`
}

// shotDemoLog 截图模式展示的中性演示日志（与真实环境完全隔离，避免泄露路径/主机名等信息；
// 行格式与统一日志一致：时间戳 [LEVEL] [module] message）。
var shotDemoLog = []string{
	"2026-08-11 09:12:01 [INFO] [app] dsh-systray v0.5.2 启动完成",
	"2026-08-11 09:12:03 [INFO] [app] 后台服务已就绪：http://127.0.0.1:3080/",
	"2026-08-11 09:12:05 [INFO] [app] 已检测到 3 个历史会话",
	"2026-08-11 09:12:07 [WARN] [app] 日志文件较大，已截断显示最近 4000 行",
	"2026-08-11 09:12:10 [INFO] [app] 导出完成：dsh-systray-export-20260811-091210-1a2b3c4d.zip",
	"2026-08-11 09:12:12 [INFO] [app] 已是最新版本（v0.5.2）",
}

// sanitizeShotLine 脱敏一行文本：替换用户路径前缀，并移除版本构建后缀（如 -wails）。
func sanitizeShotLine(s string) string {
	if !shotMode || s == "" {
		return s
	}
	s = strings.ReplaceAll(s, "-wails", "")
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		s = strings.ReplaceAll(s, home, filepath.Join("C:", "Users", "demo"))
	}
	return s
}

// ==================== 配置 ====================

// logUI 把设置页用户操作写入统一日志（模块 ui，等级按内容判定；便于检索与追溯）。
func logUI(action, detail string) {
	if detail == "" {
		log.Printf("[UI] %s", action)
	} else {
		log.Printf("[UI] %s | %s", action, detail)
	}
}

// ConfigInfo 设置页「常规/关于」所需配置快照。
type ConfigInfo struct {
	Port              int    `json:"port"`
	HarnessDir        string `json:"harnessDir"`
	StartupTimeoutSec int    `json:"startupTimeoutSec"`
	UpdateMirror      string `json:"updateMirror"`
	HarnessPrerelease bool   `json:"harnessPrerelease"`
	WebURL            string `json:"webURL"`
	Autostart         bool   `json:"autostart"`
	AutostartLaunch   bool   `json:"autostartLaunch"`
	Language          string `json:"language"` // 语言偏好：auto | zh | en
	CurLang           string `json:"curLang"`  // 解析后的生效语言：zh | en
	Proxy             string `json:"proxy"`    // 出网代理配置原值：auto | direct | 代理地址（见 netproxy.go）

	// 启动方式与官方桌面端状态（见 desktop_app.go）。设置页据此把「打开」按钮、版本/更新/
	// 重置等条目自动切换到当前生效的启动方式；桌面端缺失时 desktop 选项禁用。
	LaunchTarget     string `json:"launchTarget"`     // 用户偏好：auto | web | desktop
	LaunchResolved   string `json:"launchResolved"`   // 当前生效：web | desktop（auto 或桌面端缺失时自动回退）
	DesktopInstalled bool   `json:"desktopInstalled"` // 是否检测到官方桌面端
	DesktopVersion   string `json:"desktopVersion"`   // 官方桌面端版本（= 其内置 harness 版本）
	DesktopPath      string `json:"desktopPath"`      // 官方桌面端安装位置
	DesktopRunning   bool   `json:"desktopRunning"`   // 官方桌面端是否正在运行
	DesktopChannel   string `json:"desktopChannel"`   // 官方桌面端更新通道（固定 Nightly）
	DesktopFeedURL   string `json:"desktopFeedURL"`   // 官方桌面端更新源地址

	SyncProvider         string `json:"syncProvider"`
	SyncOneDriveClientID string `json:"syncOneDriveClientId"`
	SyncOneDriveTenant   string `json:"syncOneDriveTenant"`
	SyncOneDriveRedirect string `json:"syncOneDriveRedirect"`
	SyncCloudflareURL    string `json:"syncCloudflareUrl"`
	SyncAccountID        string `json:"syncAccountId"`
	SyncAccountName      string `json:"syncAccountName"`
	SyncAccountEmail     string `json:"syncAccountEmail"`
	SyncDeviceID         string `json:"syncDeviceId"`
}

func (a *App) GetConfig() ConfigInfo {
	hd := harnessDir
	if shotMode {
		hd = sanitizeShotHarnessDir() // 截图模式：不暴露真实目录
	}
	desktop := desktopApp()
	return ConfigInfo{
		Port:              port,
		HarnessDir:        hd,
		StartupTimeoutSec: int(startupTimeout / time.Second),
		UpdateMirror:      updateMirrorOverride,
		HarnessPrerelease: harnessPrereleaseOverride,
		WebURL:            webURL,
		Autostart:         isAutostartEnabled(),
		AutostartLaunch:   autostartLaunch,
		Language:          langPref,
		CurLang:           curLang,
		Proxy:             proxyConfigValueOf(),

		LaunchTarget:     launchTargetPref,
		LaunchResolved:   resolvedLaunchTarget(),
		DesktopInstalled: desktop.Installed,
		DesktopVersion:   desktop.Version,
		DesktopPath:      sanitizeShotPath(desktop.DisplayPath),
		DesktopRunning:   desktop.Installed && desktopAppProcessRunning(desktop),
		DesktopChannel:   desktop.Channel,
		DesktopFeedURL:   desktop.FeedURL,

		SyncProvider:         syncProviderPref,
		SyncOneDriveClientID: syncOneDriveClientID,
		SyncOneDriveTenant:   syncOneDriveTenant,
		SyncOneDriveRedirect: syncOneDriveRedirect,
		SyncCloudflareURL:    syncCloudflareURL,
		SyncAccountID:        syncAccountID,
		SyncAccountName:      syncAccountName,
		SyncAccountEmail:     syncAccountEmail,
		SyncDeviceID:         syncDeviceID,
	}
}

// SetLaunchTarget 设置托盘「打开」的默认启动方式（auto | web | desktop）；实现见 setLaunchTarget。
func (a *App) SetLaunchTarget(v string) {
	setLaunchTarget(v)
}

// setLaunchTarget 设置启动方式的实现（Wails 绑定与启动时的「不符询问」共用，无需 appCtx），
// 并同步后台服务的生命周期：解析结果为 desktop → 停止后台服务；解析结果为 web → 按需启动
// （首次走完整引导）。
//
// 立即持久化并刷新托盘文案（「打开 Web UI」/「打开 Desktop UI」）；设置页各项的显隐/禁用
// 由前端据 GetConfig 的解析结果重绘。desktop 在未装桌面端时被接受但解析回退 web
// （用户先装桌面端后无需再改一次设置）。
//
// 停服/启动都在切换生效之后：前端已就「停服会中断进行中的网页端会话」「首次启动可能需要下载
// 运行环境」弹过确认（见 main.js 的 sel-launch 处理）。
func setLaunchTarget(v string) {
	target := normalizeLaunchTarget(v)
	logUI("设置启动方式", map[string]string{
		launchTargetAuto:    "自动检测",
		launchTargetWeb:     "Web UI",
		launchTargetDesktop: "Desktop UI",
	}[target])
	launchTargetPref = target
	launchMismatchAck = "" // 显式设置：之前「保持现状」的确认不再适用（下次不符时重新询问）
	pendingHarnessDropIfModeMismatch()
	// 显式切换即当前生效方式：同步漂移检测基线，避免 2 秒轮询的 checkLaunchTargetDrift 把这次
	// 主动切换误判成「桌面端被卸载后的回退」，再叠一次「是否现在启动后台服务」询问
	//（2026-09-28 现场：下拉切回 Web UI 时该询问与端口询问叠成多窗口）。
	rememberLaunchTargetBaseline()
	saveCurrentConfig()
	refreshTrayTexts() // 托盘「打开」文案与可见性随启动方式即时切换
	if launchTargetIsDesktop() {
		stopServiceForDesktopTarget()
		return
	}
	// 服务已在运行：无需重新引导（否则会闪一下进度窗口并把状态打回「启动中」）
	if running, _, _ := resolveRunningService(); running {
		return
	}
	// 切回 Web UI：按需启动。已有引导在跑时 startServiceBootstrap 会拒绝（并发闸门）——此时
	// 不能静默吞掉：用户点的是「切回 Web UI」，至少要让他知道在等既有流程，否则表现为
	//「点了没反应」（服务未就绪的超时分支会在后台等最长 15 分钟）。
	if !startServiceBootstrap(true) {
		logUI("切换到 Web UI", "已有启动流程在进行，将在其收尾后反映服务状态")
		log.Printf("[startup] switch to web ignored: service bootstrap already running")
	}
}

// stopServiceForDesktopTarget 切到 desktop 启动方式：停止后台服务。
//
// 判据是「本进程拉起的服务进程」或「端口上确有服务在响应」——desktop 形态下两者都不该继续
// 存在（桌面端自带引擎，端口上的 dsh web 只会白占资源）。killServer 会连非本进程启动的同端口
// 监听者一并终止（见其实现），这正是切换语义所需。返回是否确实停掉了服务。
func stopServiceForDesktopTarget() bool {
	if serverCmd == nil {
		if running, _, _ := resolveRunningService(); !running {
			serverReady.Store(true) // 未运行且非失败：状态显示「已停止」而不是「启动中」
			serviceFailed.Store(false)
			refreshServiceMenu()
			return false
		}
	}
	logUI("切换到 Desktop UI", "正在停止后台服务")
	killServer()
	serverReady.Store(true)
	serviceFailed.Store(false)
	refreshServiceMenu()
	return true
}

// SetLanguage 设置界面语言偏好（auto 跟随系统 / zh / en）：立即解析生效语言，
// 持久化到 config.json，并广播 lang:changed 供前端即时重渲染。
func (a *App) SetLanguage(l string) {
	l = strings.TrimSpace(l)
	if l != "auto" && l != "zh" && l != "en" {
		return // 非法值忽略
	}
	logUI("设置界面语言", map[string]string{"auto": "跟随系统", "zh": "简体中文", "en": "English"}[l])
	langPref = normalizeLang(l)
	curLang = resolveLang(langPref)
	saveCurrentConfig()
	if appCtx != nil {
		wruntime.EventsEmit(appCtx, "lang:changed", map[string]interface{}{
			"pref":    langPref,
			"curLang": curLang,
		})
	}
	refreshTrayTexts() // 托盘菜单文案即时按新语言刷新（含服务状态行）
}

// saveCfgMu 串行化 config.json 写入：待应用插件变更（每次登记都持久化）与设置页各项改动
// 可能来自不同 Wails 绑定 goroutine，并发写会互相截断文件。
var saveCfgMu sync.Mutex

// saveCurrentConfig 把当前全局配置写回 config.json（含待应用插件变更：跨托盘重启保留）。
// 字段集合统一由 currentConfig() 汇总，避免各保存点漏字段（见其注释）。
func saveCurrentConfig() {
	saveCfgMu.Lock()
	defer saveCfgMu.Unlock()
	saveConfig(currentConfig())
}

// persistConfigFn 配置落盘入口（单测可替换，避免启动方式漂移用例改写用户真实 config.json）。
var persistConfigFn = saveCurrentConfig

func (a *App) SetAutostart(on bool) {
	logUI("设置开机自启动", map[bool]string{true: "开启", false: "关闭"}[on])
	setAutostartOn(on)
	reportSettingAutostart() // 操作记录上报（未登录时为空操作）
}

func (a *App) SetHarnessPrerelease(on bool) {
	logUI("设置预发布通道", map[bool]string{true: "开启", false: "关闭"}[on])
	harnessPrereleaseOverride = on
	saveCurrentConfig()
	reportSettingPrerelease(on) // 操作记录上报（未登录时为空操作）
}

func (a *App) SetHarnessDir(d string) {
	d = strings.TrimSpace(d)
	if d == "" {
		return
	}
	logUI("设置 Harness 目录", d)
	harnessDir = d
	harnessDirExplicit = true
	saveCurrentConfig()
}

func (a *App) SetUpdateMirror(m string) {
	m = strings.TrimSpace(m)
	logUI("设置更新镜像", m)
	updateMirrorOverride = m
	saveCurrentConfig()
}

// SetProxy 设置出网代理模式（auto | direct | 代理地址，见 netproxy.go）。
//
// 只影响后续请求：已建立的连接池不会重建（托盘重启后整体生效）。空值 = 恢复 auto。
func (a *App) SetProxy(v string) {
	v = strings.TrimSpace(v)
	if v == "" {
		v = proxyModeAuto
	}
	logUI("设置出网代理", v)
	setProxyConfigValue(v)
	setOutboundProxy(v)
	logProxyResolution()
	saveCurrentConfig()
}

func (a *App) SetPort(p int) {
	logUI("修改服务端口", fmt.Sprintf("%d", p))
	applyServerPort(p)
}

// applyServerPort 设置后台服务端口并持久化（Wails 绑定 SetPort 与启动流程里「改用端口」
// 的自动切换共用）。非法值忽略。
func applyServerPort(p int) {
	if p <= 0 || p > 65535 {
		return
	}
	port = p
	webURL = fmt.Sprintf("http://127.0.0.1:%d/", p)
	saveCurrentConfig()
}

func (a *App) SetStartupTimeoutSec(s int) {
	if s <= 0 {
		return
	}
	logUI("设置启动超时", fmt.Sprintf("%d 秒", s))
	startupTimeout = time.Duration(s) * time.Second
	saveCurrentConfig()
}

// ==================== 服务 ====================

// ServiceState 服务四态：starting / running / stopped / failed。
// RunningPort：服务当前实际运行端口（0 = 未在运行）；修改端口但未重启时，
// 该值与 ConfigInfo.Port（设置端口）不一致，前端据此显示「重启后生效」提示。
type ServiceState struct {
	State       string `json:"state"`
	Reason      string `json:"reason"`
	WebURL      string `json:"webURL"`
	RunningPort int    `json:"runningPort"`
	// FailKind 失败分类（"" | port-blocked | port-in-use）：端口不可用与插件/版本失败必须
	// 分开渲染——前者给「改用推荐端口」一键恢复入口，不做插件自愈。见 portcheck.go。
	FailKind string `json:"failKind"`
	// SuggestedPort FailKind=port-* 时推荐的可用端口（0=无）。前端据此显示「改用端口 N 并启动」。
	SuggestedPort int `json:"suggestedPort"`
	// TokenFound 是否已持有带令牌的访问链接（帮助页「Web UI 需要重新鉴权」条目据此选择
	// 正常说明或警告：服务由终端手动启动、日志轮转丢失令牌行时为 false）。
	TokenFound bool `json:"tokenFound"`
}

func (a *App) GetServiceState() ServiceState {
	// 实际端口优先：配置端口或本进程最后启动的端口（端口已改未重启场景）
	if running, rp, live := resolveRunningService(); running {
		return ServiceState{State: "running", WebURL: live, RunningPort: rp, TokenFound: webTokenFound()}
	}
	// 未运行：RunningPort 回传「最后运行端口」（0=从未启动过），供前端判断端口是否需重启生效
	last := serverStartedPort
	if serviceFailed.Load() {
		s, _ := serviceFailReason.Load().(string)
		kind, _ := serviceFailKind.Load().(string)
		suggest := 0
		if kind == failKindPortBlocked || kind == failKindPortInUse {
			// 端口确实还不可用才推荐新端口（避免端口已恢复/换过端口后仍报旧结论）
			if k, _ := probePort(port); k != portOK {
				suggest = pickFreePort(0)
			}
		}
		return ServiceState{
			State: "failed", Reason: s, FailKind: kind, SuggestedPort: suggest,
			WebURL: webURL, RunningPort: last,
		}
	}
	if serverReady.Load() {
		return ServiceState{State: "stopped", WebURL: webURL, RunningPort: last}
	}
	return ServiceState{State: "starting", WebURL: webURL, RunningPort: last}
}

// RestartService 重启后台服务（含 harness 自愈）。成功返回 true（服务就绪，
// 且已按需求弹出「是否打开 Web UI」询问）；失败返回 false（已弹错误提示）。
// 阻塞直到重启完成或失败，前端据此刷新按钮/状态。
func (a *App) RestartService() bool {
	// harness 更新/重置进行中：两者都会 killServer + 拉起服务，并发会互相踩踏
	//（重启流程的进度事件还会在更新收尾后把进度视图重新拉起——2026-09-15 现场问题）。
	if harnessOpBusy.Load() {
		showMessageBox("正在更新或重置 DeepSeek Harness，请等待流程完成后再重启服务。", appName)
		return false
	}
	logUI("重启后台服务", "")
	return restartBackgroundService(func(stage string) {
		wruntime.EventsEmit(appCtx, "service:restart", map[string]interface{}{"stage": stage})
	})
}

// ==================== 日志 ====================

// LogTail 日志增量读取：Lines 为新增行，NextOffset 为下一次读取的起点。
// Reset 为 true 表示文件已被轮转/截断（offset 越过文件末尾）：前端应清空视图，
// 重新加载归档与基础文件——保证「已写入的内容」不因轮转/清空而从页面上消失。
type LogTail struct {
	Lines      []string `json:"lines"`
	NextOffset int64    `json:"nextOffset"`
	Reset      bool     `json:"reset"`
}

// LogFile 日志文件选项。
type LogFile struct {
	Name   string `json:"name"`
	Path   string `json:"path"`
	Exists bool   `json:"exists"`
	Size   int64  `json:"size"`
}

// logNameAllowed 校验日志文件名：仅允许 logDir 下单个 *.log 文件。
// 拒绝空名、".." 与任何路径分隔符（防路径穿越）。动态枚举与外部 name 参数共用此校验。
func logNameAllowed(name string) bool {
	if name == "" || name == "." || name == ".." {
		return false
	}
	if strings.ContainsAny(name, `/\`) || strings.Contains(name, "..") {
		return false
	}
	return strings.HasSuffix(strings.ToLower(name), ".log")
}

// logFilePath 返回 logDir 下校验通过的日志文件完整路径；name 非法时返回空串。
func logFilePath(name string) string {
	if !logNameAllowed(name) {
		return ""
	}
	return filepath.Join(logDir, name)
}

// GetLogFiles 返回日志页可查看的日志文件列表：统一日志后仅 dsh-systray.log 一项
// （所有行为与子进程输出合并写入该文件；行内带时间戳/等级/模块，前端按等级着色）。
func (a *App) GetLogFiles() []LogFile {
	p := unifiedLogPath()
	lf := LogFile{Name: unifiedLogName, Path: sanitizeShotPath(p), Exists: false}
	if fi, err := os.Stat(p); err == nil {
		lf.Exists = true
		lf.Size = fi.Size()
	}
	return []LogFile{lf}
}

func (a *App) GetLogPath(name string) string {
	p := logFilePath(name)
	if p == "" {
		return ""
	}
	return sanitizeShotPath(p)
}

// CopyToClipboard 把文本复制到系统剪贴板（日志页路径「点击复制」）。
// 返回错误时前端显示失败提示（如剪贴板被其他进程瞬时占用）。
func (a *App) CopyToClipboard(text string) error {
	if text == "" {
		return nil
	}
	return setClipboardText(text)
}

// ReadLogTail 从 offset 起增量读取指定日志（前端定时轮询）。offset 越过文件末尾
// （文件被轮转 rename 后新基础文件变短、或被清空/截断）时置 Reset=true 并从头重读：
// 此前直接跳到当前末尾，会把「轮转后、下一次轮询前」新写入的行整体跳过——mac 每次
// 服务重启都会轮转日志，这段现场正是排障最需要的部分。
// 截图模式下返回固定演示日志，与真实环境完全隔离（防止截图泄露路径/主机名等敏感信息）。
func (a *App) ReadLogTail(name string, offset int64) LogTail {
	if shotMode {
		return LogTail{Lines: shotDemoLog, NextOffset: int64(len(strings.Join(shotDemoLog, "\n")) + 1)}
	}
	p := logFilePath(name)
	if p == "" {
		return LogTail{}
	}
	f, err := os.Open(p)
	if err != nil {
		return LogTail{}
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return LogTail{}
	}
	reset := false
	if offset > st.Size() || offset < 0 {
		offset = 0
		reset = true // 轮转/截断：从头重读，前端清空视图后重载归档+基础文件
	}
	if _, err := f.Seek(offset, 0); err != nil {
		return LogTail{}
	}
	buf := make([]byte, st.Size()-offset)
	n, _ := f.Read(buf)
	chunk := string(buf[:n])
	var lines []string
	for _, ln := range strings.Split(chunk, "\n") {
		ln = strings.TrimRight(ln, "\r")
		if ln != "" {
			lines = append(lines, sanitizeShotLine(ln))
		}
	}
	return LogTail{Lines: lines, NextOffset: offset + int64(n), Reset: reset}
}

// ReadLogArchives 读取统一日志的轮转归档（.3/.2/.1，按时间从旧到新合并）。日志页在
// 首次加载与检测到轮转（ReadLogTail.Reset）时调用，把归档 + 基础文件拼成完整历史——
// 「日志页完整显示所有已写入内容」：轮转前的内容不再因文件被 rename 而不可见。
// 截图模式返回空（前端用演示日志）。
func (a *App) ReadLogArchives() LogTail {
	if shotMode {
		return LogTail{}
	}
	base := unifiedLogPath()
	var lines []string
	for _, suffix := range []string{".3", ".2", ".1"} {
		data, err := os.ReadFile(base + suffix)
		if err != nil {
			continue
		}
		for _, ln := range strings.Split(string(data), "\n") {
			ln = strings.TrimRight(ln, "\r")
			if ln != "" {
				lines = append(lines, sanitizeShotLine(ln))
			}
		}
	}
	return LogTail{Lines: lines, NextOffset: -1}
}

// ClearLog 清空指定日志（连同轮转归档一起删除——否则清空后归档仍在，日志页重载会
// 重新出现「已清空」的历史内容）。
func (a *App) ClearLog(name string) {
	if !logNameAllowed(name) {
		return
	}
	logUI("清空日志", name)
	_ = os.WriteFile(filepath.Join(logDir, name), nil, 0o644)
	for _, suffix := range []string{".1", ".2", ".3"} {
		_ = os.Remove(filepath.Join(logDir, name+suffix))
	}
}

// ==================== 更新 ====================

// Versions 关于页版本信息。
type Versions struct {
	App     string `json:"app"`
	Harness string `json:"harness"`
	// Engine 该 harness 版本来自哪个引擎：web（托盘自带的 dsh web）| desktop（官方桌面端内置）。
	// 设置页据此切换版本行的副标题与可用操作（见 main.js 的 applyLaunchMode）。
	Engine string `json:"engine"`
}

func (a *App) GetVersions() Versions {
	// desktop 启动方式：harness 随桌面端内置、版本与桌面壳一致（官方发布规则），因此取桌面端版本；
	// 检测不到（刚卸载等）时不编造版本号，前端显示「—」。
	if launchTargetIsDesktop() {
		return Versions{
			App:     sanitizeShotVersion(withV(appVersion)),
			Harness: sanitizeShotLine(desktopVersionForDisplay()),
			Engine:  launchTargetDesktop,
		}
	}
	hv := installedHarnessVersion()
	if shotMode && hv == "" {
		hv = "0.1.1" // 截图模式且本机无 harness 目录时给出中性演示版本
	}
	return Versions{
		App:     sanitizeShotVersion(withV(appVersion)),
		Harness: sanitizeShotLine(hv),
		Engine:  launchTargetWeb,
	}
}

// ModuleUpdate 单一模块（dsh-systray / DeepSeek Harness）手动检查更新的结果。
type ModuleUpdate struct {
	Current   string `json:"current"` // 当前已装版本（获取失败可能为空）
	Latest    string `json:"latest"`  // 远端最新可用版本
	HasUpdate bool   `json:"hasUpdate"`
	Note      string `json:"note"`  // 非网络失败场景的说明（如“仓库仅有预发布而通道未开”）；空为无
	Error     string `json:"error"` // 检查失败原因（网络等）
}

// CheckSystrayUpdate 检查 dsh-systray 自身是否有新版本（GitHub Release latest）。不弹原生对话框。
func (a *App) CheckSystrayUpdate() ModuleUpdate {
	info := ModuleUpdate{Current: appVersion}
	if appVersion == "" || appVersion == "dev" {
		info.Error = "当前为开发版本（dev），未启用版本检查。"
		return info
	}
	rel, err := fetchLatestRelease()
	if err != nil {
		info.Error = err.Error()
	} else if isNewerVersion(rel.TagName, appVersion) {
		info.HasUpdate = true
		info.Latest = rel.TagName
	} else {
		info.Latest = withV(appVersion)
	}
	logUI("检查 dsh-systray 更新", fmt.Sprintf("当前 %s | %s", withV(info.Current), moduleUpdateLogText(&info)))
	return info
}

// CheckHarnessUpdate 检查 DeepSeek Harness 是否有新版本（GitHub Release，按「预发布通道」开关联动）。
// 仅网络等真实失败才返回 Error；仓库只有预发布而通道关闭时返回 Note 说明（不再误报“无法获取”）。
//
// 启动方式为 desktop 时改查官方桌面端的更新源：harness 随桌面端内置、与桌面壳同版本，
// 更新也必须作为整体进行（见 desktop_app.go 的 checkDesktopUpdate）。
func (a *App) CheckHarnessUpdate() ModuleUpdate {
	if launchTargetIsDesktop() {
		info := checkDesktopUpdate()
		logUI("检查桌面端更新", fmt.Sprintf("当前 %s | %s", orDash(info.Current), moduleUpdateLogText(&info)))
		return info
	}
	latest, cur, newer, note := queryHarnessUpdate()
	info := ModuleUpdate{Current: cur, Latest: latest, HasUpdate: newer, Note: note}
	if latest == "" && note == "" {
		info.Error = "无法获取 DeepSeek Harness 最新版本，请检查网络后重试。"
	}
	logUI("检查 Harness 更新", fmt.Sprintf("当前 %s | %s", orDash(cur), moduleUpdateLogText(&info)))
	return info
}

// moduleUpdateLogText 检查结果的日志摘要文本。
func moduleUpdateLogText(info *ModuleUpdate) string {
	switch {
	case info.Error != "":
		return "失败：" + info.Error
	case info.HasUpdate:
		return "有新版本 " + withV(info.Latest)
	case info.Note != "":
		return "已是最新（" + info.Note + "）"
	default:
		return "已是最新"
	}
}

func orDash(s string) string {
	if s == "" {
		return "—"
	}
	return s
}

// StartHarnessUpdate 按最新版更新 DeepSeek Harness（快照/回滚/重启校验，进度走 splash）。
// 启动方式为 desktop 时转交桌面端更新（下载官方安装包 + 启动安装向导），
// 不把 npm 版 harness 装进桌面端内置的运行时。
func (a *App) StartHarnessUpdate() {
	if launchTargetIsDesktop() {
		a.StartDesktopUpdate()
		return
	}
	if pluginBatchRunning() {
		showMessageBox("正在批量处理插件（更新/删除），请等待完成后再更新 DeepSeek Harness。", appName)
		return
	}
	latest, _, newer, _ := queryHarnessUpdate()
	if !newer || latest == "" {
		return
	}
	logUI("开始更新 DeepSeek Harness", "v"+latest)
	if appCtx != nil {
		wruntime.WindowShow(appCtx)
	}
	go runHarnessUpdate(latest)
}

// StartUpdate 开始下载并应用更新（进度走 splash 事件，窗口自动显示）。
func (a *App) StartUpdate() {
	rel, err := fetchLatestRelease()
	if err != nil {
		showMessageBox("检查更新失败：\n"+err.Error(), appName)
		return
	}
	if !isNewerVersion(rel.TagName, appVersion) {
		return
	}
	logUI("开始更新 dsh-systray", rel.TagName)
	startUpdateApplyWithUI(rel)
}

// startUpdateApplyWithUI 自动检查与手动路径共用的更新入口：显示主窗口并置前后，异步执行
// 下载安装。设置窗口通常 StartHidden 启动——自动检查路径若只调 startUpdateApply，进度事件
// 只发向隐藏的前端，用户点击「立即更新」后看不到任何 UI 变化（表现为"点击更新没有反应"）。
func startUpdateApplyWithUI(rel *latestRelease) {
	log.Printf("update apply confirmed, showing progress for %s", rel.TagName)
	if appCtx != nil {
		wruntime.WindowShow(appCtx)
		ensureMainWindowForeground()
	}
	setSplashPhase("update")
	go startUpdateApply(rel)
}

// CancelUpdate 取消进行中的更新（前端 splash 视图「取消更新」按钮）。
func (a *App) CancelUpdate() {
	logUI("取消更新", "")
	if pendingApplyActive.Load() {
		pendingApplyCancel.Store(true) // 当前条目结束后停止；已完成项保留
		return
	}
	cancelActiveUpdate()
}

// ==================== 插件检查 / 更新（关于页「插件」卡片，按插件单独操作） ====================

// GetInstalledPlugins 罗列用户通过 dsh add / dsh web add 安装的插件：
// 含当前已装版本、安装来源（npm/github/file/tarball）与可否更新。
// 只返回当前启动方式对应环境的插件（web 启动 → profiles/web，desktop 启动 → profiles/desktop），
// 另一环境的插件不显示、行内操作也不会落到它上面（见 plugin_env.go）。
// 截图模式返回演示清单（不暴露真实路径/来源）。
func (a *App) GetInstalledPlugins() []PluginRow {
	if shotMode {
		return shotPlugins()
	}
	return markPendingPluginRows(activePluginRows())
}

// markPendingPluginRows 给已登记待应用变更的插件行打标记（前端据此显示「待应用」与「撤销」，
// 并隐藏该行的更新/删除按钮）。
func markPendingPluginRows(rows []PluginRow) []PluginRow {
	marks := pluginPendingMarks()
	risks := pluginPendingRisks()
	if len(marks) == 0 {
		return rows
	}
	for i := range rows {
		if op, ok := marks[rows[i].Name]; ok {
			rows[i].PendingOp = op
			rows[i].PendingRisk = risks[rows[i].Name]
		}
	}
	return rows
}

// CheckPluginUpdate 检查单个插件是否有新版本（纯查询，结果交前端行内展示）：
// npm registry 安装查 dist-tag latest；github 安装按默认分支 package.json 版本判定。
// id 为行 ID（同名多 spec 时带 spec，见 PluginRow.ID）或包名；按包名解析时优先落在当前环境
// 的那一行（同一插件在两套环境里 spec 可能不同、都能声明）。
func (a *App) CheckPluginUpdate(id string) PluginCheckResult {
	if shotMode {
		return shotPluginCheck(id)
	}
	row, ok := findActivePluginRowByIDOrName(id)
	if !ok {
		return PluginCheckResult{Name: id, Error: T("未找到该插件，可能已被移除。")}
	}
	res := a.checkGithubPluginRetryingAuth(row)
	state := "已是最新"
	if res.Error != "" {
		state = "失败：" + res.Error
	} else if res.HasUpdate {
		state = fmt.Sprintf("有新版本 %s", withV(res.Latest))
	}
	logUI("检查插件更新", fmt.Sprintf("%s（当前 %s）| %s", res.Name, orDash(res.Current), state))
	return res
}

// checkGithubPluginRetryingAuth 私有仓库插件的检查更新：GitHub 来源的凭据结论只由直连通道给出
// （404=看不到仓库，401=带的凭据被拒）。凭据被拒时说明本进程缓存的是上一条 token
// （用户重新授权后 token 已换新），丢弃缓存重查一次即可自愈；其余「仓库不可见」引导 gh
// 设备流授权后重试一次。两步之后仍失败才把错误交给界面。
func (a *App) checkGithubPluginRetryingAuth(row PluginRow) PluginCheckResult {
	res := checkPluginUpdateByRow(row)
	if row.Source != "github" {
		return res
	}
	if _, err := fetchPluginLatest(row); err != nil {
		var rejected *githubAuthRejectedError
		if errors.As(err, &rejected) {
			invalidateGHToken()
			res = checkPluginUpdateByRow(row)
		}
	}
	if res.Error != "" && strings.Contains(res.Error, repoNotVisibleMsg) {
		if owner, repo, ok := githubRepoFromSpec(row.Spec); ok && promptGitHubAuth(row.Name, owner+"/"+repo) {
			res = checkPluginUpdateByRow(row)
		}
	}
	return res
}

// StartPluginUpdate 登记一条「更新到最新版」的待应用变更：**不立即执行、不停服、不切窗口**，
// 只把变更放入待应用区并提示需要重启生效；用户在关闭设置窗口时确认、或在关于页点「立即应用」
// 时整批执行（多项合并为一次服务重启）。拒绝原因经 plugin:op:done 事件回报行内。
func (a *App) StartPluginUpdate(id string) {
	if shotMode {
		return
	}
	logUI("登记插件更新（待应用）", id)
	pluginOpStage(id, "update")
}

// PickLocalPluginPath 本地插件「选择目录更新」第一步：目录选择框 → 校验为同一插件 →
// 返回所选目录版本与相对当前版本的关系（前端据此提示「覆盖更新」或「已是最新」）。
// 目录选择被取消返回 Canceled=true；本地来源以外的插件不提供该入口。
func (a *App) PickLocalPluginPath(id string) PluginLocalPick {
	if shotMode {
		return PluginLocalPick{Canceled: true}
	}
	row, ok := findActivePluginRowByIDOrName(id)
	if !ok {
		return PluginLocalPick{Error: T("未找到该插件，可能已被移除。")}
	}
	p, err := wruntime.OpenDirectoryDialog(appCtx, wruntime.OpenDialogOptions{
		Title: "选择插件 " + row.Name + " 的新版本目录",
	})
	if err != nil || p == "" {
		return PluginLocalPick{Canceled: true}
	}
	name, ver, err := packageMeta(p)
	if err != nil {
		return PluginLocalPick{Path: p, Error: err.Error()}
	}
	if name != row.Name {
		return PluginLocalPick{Path: p, Error: fmt.Sprintf(
			"所选目录不是插件 %s（目录 package.json 的 name=%s）", row.Name, name)}
	}
	logUI("选择本地插件目录", fmt.Sprintf("%s（当前 v%s → 所选 v%s）", row.Name, orDash(row.Version), orDash(ver)))
	return PluginLocalPick{Path: p, Version: ver, Current: row.Version, Relation: localPickRelation(row.Version, ver)}
}

// ApplyLocalPluginUpdate 把本地插件覆盖更新为所选目录（前端确认后调用）。执行中服务短暂
// 重启，失败自动回退到更新前版本。
func (a *App) ApplyLocalPluginUpdate(id, dir string) {
	if shotMode {
		return
	}
	row, ok := findActivePluginRowByIDOrName(id)
	if !ok {
		showMessageBox(T("未找到该插件，可能已被移除。"), appName)
		return
	}
	name, ver, err := packageMeta(dir)
	if err != nil {
		showMessageBox("无法更新本地插件：\n"+err.Error(), appName)
		return
	}
	if name != row.Name {
		showMessageBox(fmt.Sprintf("无法更新本地插件：\n所选目录不是插件 %s（目录 package.json 的 name=%s）。", row.Name, name), appName)
		return
	}
	logUI("更新本地插件", fmt.Sprintf("%s → %s（v%s）", row.Name, dir, orDash(ver)))
	if appCtx != nil {
		wruntime.WindowShow(appCtx)
	}
	go runLocalPluginUpdate(row, dir)
}

// EnablePlugin 登记一条「启用」的待应用变更（前端「启用」按钮）：被禁用的插件与更新、删除
// 共用同一个待应用区，关闭设置窗口或点「立即应用」时整批执行（停一次服务、统一启动校验后
// 只重启一次）。启用后仍不兼容时，批末自愈会自动重新禁用它——等价原立即路径的「启用失败
// 自动重新禁用」，但不再与其它并发操作抢服务端口。
func (a *App) EnablePlugin(id string) {
	if shotMode {
		return
	}
	logUI("登记插件启用（待应用）", id)
	pluginOpStage(id, "enable")
}

// RemovePlugin 登记一条「删除」的待应用变更（前端确认后调用）：不立即执行，与更新共用同一个
// 待应用区，关闭设置窗口或点「立即应用」时整批执行（一次重启）。
func (a *App) RemovePlugin(id string) {
	if shotMode {
		return
	}
	logUI("登记插件删除（待应用）", id)
	pluginOpStage(id, "remove")
}

// ApplyPendingPluginChanges 应用全部待应用变更（关于页「立即应用」）：Harness 先、插件后。
// 返回是否受理。
func (a *App) ApplyPendingPluginChanges() bool {
	if shotMode {
		return false
	}
	logUI("应用待应用变更", fmt.Sprintf("%d 项", pendingChangeCount()))
	if appCtx != nil {
		wruntime.WindowShow(appCtx)
	}
	ok, why := pendingApplyStart()
	if !ok && why != "" {
		showMessageBox(why, appName)
	}
	return ok
}

// DiscardPendingPluginChange 撤销一条待应用变更（行内 / 提示区「撤销」）。
func (a *App) DiscardPendingPluginChange(id string) bool {
	if shotMode {
		return false
	}
	return pluginOpDiscard(id)
}

// DiscardAllPendingPluginChanges 撤销全部待应用变更（提示区「全部撤销」）。返回撤销条数
// （0 = 无待应用变更）。
func (a *App) DiscardAllPendingPluginChanges() int {
	if shotMode {
		return 0
	}
	return pluginOpDiscardAll()
}

// GetPendingPluginChanges 返回待应用变更列表（关于页提示条：只用于显示待生效数量）。
// 截图/演示模式恒为空——提示条是否出现取决于用户当次登记状态，会让截图结果不确定。
func (a *App) GetPendingPluginChanges() []PendingPluginChange {
	if shotMode {
		return nil
	}
	return pluginPendingList()
}

// ResetStats 重置弹窗展示的将清除内容数量（供用户勾选前参考）。
type ResetStats struct {
	SessionCount int `json:"sessionCount"` // 将清除的会话记录数
	PluginCount  int `json:"pluginCount"`  // 将清除的已安装插件数
}

// GetResetStats 返回重置弹窗所需的统计：会话记录数量、已安装插件数量。
func (a *App) GetResetStats() ResetStats {
	return ResetStats{
		SessionCount: countResetSessions(),
		PluginCount:  countInstalledPlugins(),
	}
}

// ResetHarness 重置 DeepSeek Harness（前端勾选弹窗确认后调用）：
// harness 全新安装始终执行（必选项）；targetVersion 为用户从「重置目标版本」下拉选择的
// 任意官方 npm 已发布版本（含高于当前版本=升级重装与预发布；默认当前版本=同版本重装）；
// clearSessions / clearPlugins 按勾选物理删除对应数据（会话记录 / 已安装插件）。
// 异步执行：进度走 splash 事件，完成/失败以弹窗提示。
func (a *App) ResetHarness(clearSessions, clearPlugins bool, targetVersion string) {
	if launchTargetIsDesktop() {
		// 防御性拦截：桌面端形态下走的是「重置桌面端」（ResetDesktopApp：清数据 + 官方安装包
		// 交给安装向导），本入口只装 npm 版 harness——旧前端 / 直接调用会把 npm 版装进
		// harnessDir 而与桌面端状态错位。
		showMessageBox("当前启动方式为官方桌面端，请使用「重置桌面端」。\n（本入口只对「Web UI」启动方式的 harness 生效。）", appName)
		return
	}
	if pluginBatchRunning() {
		showMessageBox("正在批量处理插件（更新/删除），请等待完成后再重置 DeepSeek Harness。", appName)
		return
	}
	logUI("重置服务", fmt.Sprintf("clearSessions=%v clearPlugins=%v target=%s", clearSessions, clearPlugins, orDash(targetVersion)))
	if appCtx != nil {
		wruntime.WindowShow(appCtx)
	}
	go runHarnessReset(clearSessions, clearPlugins, targetVersion)
}

// GetResetVersions 返回重置弹窗「重置目标版本」下拉所需数据：当前已装版本、全部候选
// （web 形态 = npm 已发布版本全量：含高于当前版本与预发布；desktop 形态 = 官方更新源当前版本 +
// 本机已有安装包；均按新→旧）、默认选中（优先当前版本=同版本重装）与边界说明。
// web 形态无候选时 Default 仍给出具体降级目标（官方最新稳定版语义），保证执行期不再触网查版本。
// 源码形态不支持重置；查询失败（网络/registry/CDN）时 Options 为空、Note 携带原因，前端据此禁用确认。
func (a *App) GetResetVersions() ResetVersionInfo {
	if launchTargetIsDesktop() {
		// desktop 启动方式：重装的是官方桌面端（harness 随安装包内置），候选来自官方更新源当前版本
		// 与本机已有安装包；执行方式为「准备安装包 + 启动官方安装向导」（见 desktop_reset.go）。
		info := desktopApp()
		if shotMode {
			// 截图模式：不触网、不扫本机，给出静态中性候选（与真实版本完全隔离）
			return ResetVersionInfo{Form: "desktop", Current: "0.2.0-rc.2",
				Options: []ResetVersionOption{{Version: "0.2.0-rc.2"}, {Version: "0.1.7-rc.2"}},
				Default: "0.2.0-rc.2"}
		}
		locals := scanLocalDesktopInstallers()
		feedURL := strings.TrimSpace(info.FeedURL)
		if feedURL == "" {
			// 第三方构建没有 app-update.yml：重置要换回官方版本，用平台兜底源取官方最新版本。
			feedURL = desktopFeedURL("", "", runtime.GOOS, runtime.GOARCH)
		}
		feedVersion := ""
		note := ""
		if feed, err := fetchDesktopFeed(feedURL); err == nil {
			feedVersion = feed.Version
		} else {
			note = "无法获取官方更新源版本：" + err.Error()
		}
		// 第三方构建的版本在官方源里不存在，不能作为「同版本重装」候选。
		currentForOptions := info.Version
		if info.Origin == desktopOriginUnofficial {
			currentForOptions = ""
		}
		opts, def := buildDesktopResetOptions(feedVersion, currentForOptions, locals)
		thirdPartyOpts, tpErr := thirdPartyResetOptions()
		if tpErr != nil {
			log.Printf("desktop reset: third-party options unavailable: %v", tpErr)
		}
		opts = mergeDesktopResetOptions(opts, thirdPartyOpts)
		if def == "" && len(opts) > 0 {
			def = opts[0].Version
		}
		// 当前装的是第三方构建且列表含该版本：默认同版本重装。
		if info.Origin == desktopOriginUnofficial && info.Version != "" && hasResetOption(opts, info.Version) {
			def = info.Version
		}
		out := ResetVersionInfo{Form: "desktop", Current: info.Version, Options: opts, Default: def}
		switch {
		case len(opts) == 0:
			out.Note = "没有可用的重装版本：官方更新源不可达，且本机没有已下载的安装包。\n请检查网络，或用「选择本地安装包」指定本机已有的官方安装包。"
		case info.Origin == desktopOriginUnofficial:
			out.Note = TF(T("当前安装的是第三方构建（非官方）。选择目标版本后将重新下载并覆盖安装（默认 %s）。"), withV(def))
		case note != "":
			out.Note = note + "\n本机已有安装包的版本仍可离线重装。"
		case def != "" && def != info.Version:
			out.Note = "当前版本不在候选列表内，默认选中 " + withV(def) + "；可用「选择本地安装包」指定本机已有的安装包重装当前版本。"
		}
		if len(thirdPartyOpts) > 0 {
			out.Note = strings.TrimSpace(out.Note + "\n" + T("列表中的「第三方构建」为非官方自动构建。"))
		}
		return out
	}
	if isSourceHarnessDir() {
		return ResetVersionInfo{Form: "source",
			Note: "当前为源码 checkout 形态，暂不支持自动清空目录重装；请先在 Web UI 切换到 npm 预构建形态。"}
	}
	if shotMode {
		// 截图模式：不触网，给出静态中性候选（与真实版本完全隔离）
		return ResetVersionInfo{Form: "npm", Current: "0.1.1",
			Options: []ResetVersionOption{{Version: "0.1.0", Prerelease: false}}, Default: "0.1.0"}
	}
	cur := installedHarnessVersion()
	versions, err := npmHarnessPublishedVersions()
	if err != nil {
		return ResetVersionInfo{Form: "npm", Current: cur, Note: "查询 npm 已发布版本失败：" + err.Error()}
	}
	opts, def := buildResetVersionOptions(versions, cur)
	info := ResetVersionInfo{Form: "npm", Current: cur, Options: opts, Default: def}
	switch {
	case cur == "":
		info.Note = "未能识别当前已装版本，已列出全部官方版本供选择（默认取最新稳定版）。"
	case def != "" && def != cur:
		info.Note = "当前版本不在 npm 已发布列表中，默认选中最近可用稳定版 " + withV(def) + "；选择更高版本可升级重装。"
	}
	return info
}

// ==================== 导出 ====================

// ExportOption 导出页可选项状态。
type ExportOption struct {
	Kind     string `json:"kind"`
	Label    string `json:"label"`
	Sub      string `json:"sub"`
	Selected bool   `json:"selected"`
}

// GetExportOptions 返回导出页三选项的默认状态（sessions 默认选中）。
func (a *App) GetExportOptions() []ExportOption {
	return []ExportOption{
		{Kind: "sessions", Label: "所有历史会话", Sub: "sessions.zip · ~/.dsh/sessions", Selected: true},
		{Kind: "plugins", Label: "已安装的插件", Sub: "plugins.zip · 通过 dsh add 安装的插件", Selected: false},
		{Kind: "files", Label: "需要打包的文件目录", Sub: "files.zip · 恢复时选择解压位置", Selected: false},
	}
}

// PickExportDir 让用户选择一个要打包的目录（添加到 files 列表）。
func (a *App) PickExportDir() (string, error) {
	p, err := wruntime.OpenDirectoryDialog(appCtx, wruntime.OpenDialogOptions{
		Title: "选择要打包的目录",
	})
	if err != nil {
		return "", err
	}
	if p != "" {
		logUI("选择导出目录", p)
	}
	return p, nil
}

// normalizeDirKey 目录去重键：Windows 忽略大小写，消除尾部分隔符差异。
func normalizeDirKey(d string) string {
	d = filepath.Clean(d)
	if runtime.GOOS == "windows" {
		d = strings.ToLower(d)
	}
	return d
}

// PickSavePath 让用户选择导出压缩包的保存位置（SaveFileDialog），返回完整文件路径；取消返回空。
func (a *App) PickSavePath() (string, error) {
	p, err := wruntime.SaveFileDialog(appCtx, wruntime.SaveDialogOptions{
		Title:                "选择导出压缩包的保存位置",
		DefaultFilename:      fmt.Sprintf("dsh-systray-export-%s.zip", time.Now().Format("20060102-150405")),
		DefaultDirectory:     homeDownloads(),
		CanCreateDirectories: true,
		Filters: []wruntime.FileFilter{
			{DisplayName: "ZIP 压缩包 (*.zip)", Pattern: "*.zip"},
		},
	})
	if err != nil {
		return "", err
	}
	return p, nil
}

// StartExport 开始导出：勾选项打包为 dsh-systray-export-*.zip。
// savePath 为导出压缩包的保存路径（用户通过 SaveFileDialog 选择）；为空时保存到系统下载目录。
// 目录列表做去重兜底；进度与结果通过事件 export:progress / export:done 推送。
func (a *App) StartExport(includeSessions, includePlugins, includeFiles bool, dirs []string, savePath string) {
	// 去重（与前端规则一致：Windows 大小写不敏感 + 消除尾分隔符）
	seen := map[string]bool{}
	uniq := make([]string, 0, len(dirs))
	for _, d := range dirs {
		if d == "" {
			continue
		}
		k := normalizeDirKey(d)
		if seen[k] {
			continue
		}
		seen[k] = true
		uniq = append(uniq, d)
	}
	logUI("开始导出", fmt.Sprintf("sessions=%v plugins=%v files=%v 目录数=%d 保存到=%s",
		includeSessions, includePlugins, includeFiles, len(uniq), orDash(strings.TrimSpace(savePath))))
	go func() {
		destFile := strings.TrimSpace(savePath)
		// 每个打包阶段（会话/插件/文件/压缩）的首条进度也写入统一日志，便于事后排查
		lastPhase := ""
		final, err := buildExportZip(includeSessions, includePlugins, includeFiles, uniq, homeDownloads(), func(t string, pct float64) {
			if t != "" && t != lastPhase {
				lastPhase = t
				log.Printf("export phase: %s", t)
			}
			if appCtx != nil {
				wruntime.EventsEmit(appCtx, "export:progress", map[string]interface{}{"text": t, "pct": pct})
			}
		}, destFile)
		if appCtx == nil {
			return
		}
		if err != nil {
			logUI("导出失败", err.Error())
			wruntime.EventsEmit(appCtx, "export:done", map[string]interface{}{"error": err.Error()})
			return
		}
		logUI("导出完成", final)
		wruntime.EventsEmit(appCtx, "export:done", map[string]interface{}{"path": final})
	}()
}

// OpenExportDir 打开导出包所在目录并在资源管理器中选中该文件
// （需求：导出完成后便于核对落盘位置）。路径不存在时按目录尝试打开。
func (a *App) OpenExportDir(path string) {
	if path == "" {
		return
	}
	logUI("打开导出目录", filepath.Dir(path))
	revealFile(path)
}

// ==================== 导入 ====================

// ImportItem 解析出的可恢复项。
type ImportItem struct {
	Kind  string `json:"kind"`
	Label string `json:"label"`
	Size  int64  `json:"size"`
}

var (
	importZipPath string
	importItems   []importItem
	// pendingRestore PreviewRestore 成功后暂存的内层子包临时文件（ApplyRestore 消费后清理）。
	// 一次性只允许一个待恢复项：恢复按钮逐个操作，前端 await Preview → Apply 串行完成。
	pendingRestore struct {
		mu        sync.Mutex
		kind      string
		innerZip  string
		innerCln  func()
		filesDest string
	}
)

// RestorePreview 恢复前的冲突预览（前端据此弹窗询问是否覆盖）。
type RestorePreview struct {
	Canceled  bool     `json:"canceled"`  // files 目录选择被取消，或对话框未选
	Conflict  bool     `json:"conflict"`  // 检测到与现有内容冲突
	Conflicts int      `json:"conflicts"` // 冲突项数
	Tops      []string `json:"tops"`      // 冲突顶层名称（最多列前 5 个）
	Error     string   `json:"error"`     // 准备失败原因
}

// ImportPickResult 选择压缩包后的结果（完整路径 + 可恢复项）。
type ImportPickResult struct {
	Path  string       `json:"path"`
	Items []ImportItem `json:"items"`
}

// RestoreBusy 是否有恢复任务占用（运行中或处于不可中断的共享自愈阶段）：
// 此期间禁止重新选择导入包，否则前端导入项状态会被复位、后端也会出现新旧包混用。
func (a *App) RestoreBusy() bool {
	return importRestoreRunning() || importRestoreHealing()
}

// ImportInflight 仍在处理中的恢复项 kind（队列里尚未发布结果的任务）：
// 前端兜底计时到点时用它向后端确认「这一行是否还在跑」，避免误解锁后重试被后端拒绝。
func (a *App) ImportInflight() []string {
	importQMu.Lock()
	defer importQMu.Unlock()
	out := make([]string, 0, len(importQueue))
	for _, t := range importQueue {
		if !t.sent {
			out = append(out, t.kind)
		}
	}
	sort.Strings(out)
	return out
}

// ImportPick 选择导入压缩包并解析（原生文件对话框）。
// 恢复进行中直接拒绝：重新选择会把 importZipPath/importItems 换成新包，而已入队的任务
// 仍按旧包解出的内容在跑，前端状态也会被复位（2026-09-13 现场问题）。
func (a *App) ImportPick() (*ImportPickResult, error) {
	if shotMode {
		// 截图模式：直接返回演示可恢复项（不弹文件对话框、不暴露真实路径）
		return &ImportPickResult{
			Path: "dsh-systray-export-20260903-091210-1a2b3c4d.zip",
			Items: []ImportItem{
				{Kind: "sessions", Label: T("历史会话记录"), Size: 2482124},
				{Kind: "plugins", Label: T("已安装插件"), Size: 1892356},
				{Kind: "files", Label: T("自选文件目录"), Size: 128512000},
			},
		}, nil
	}
	if a.RestoreBusy() {
		logUI("拒绝重新选择导入包", "恢复进行中")
		return nil, fmt.Errorf("正在恢复导入项，请等待完成或先取消后再添加压缩包。")
	}
	p, err := wruntime.OpenFileDialog(appCtx, wruntime.OpenDialogOptions{
		Title: "选择 dsh-systray 导出压缩包",
		Filters: []wruntime.FileFilter{
			{DisplayName: "dsh-systray 导出包 (*.zip)", Pattern: "*.zip"},
			{DisplayName: "ZIP 压缩包 (*.zip)", Pattern: "*.zip"},
			{DisplayName: "所有文件 (*.*)", Pattern: "*.*"},
		},
	})
	if err != nil || p == "" {
		return nil, err
	}
	items, err := parseExportZip(p)
	if err != nil {
		return nil, err
	}
	logUI("选择导入压缩包", fmt.Sprintf("%s（%d 项）", p, len(items)))
	importZipPath = p
	importItems = items
	out := make([]ImportItem, 0, len(items))
	for _, it := range items {
		out = append(out, ImportItem{Kind: it.Kind, Label: it.Label, Size: it.Size})
	}
	return &ImportPickResult{Path: p, Items: out}, nil
}

// GetImportItems 返回当前已解析的导入项。
func (a *App) GetImportItems() []ImportItem {
	out := make([]ImportItem, 0, len(importItems))
	for _, it := range importItems {
		out = append(out, ImportItem{Kind: it.Kind, Label: it.Label, Size: it.Size})
	}
	return out
}

// PreviewRestore 恢复前的准备与冲突检测（供前端弹窗询问是否覆盖）：
//  1. files 类目先让用户选择解压位置（取消 → Canceled）；
//  2. 从总 zip 解出内层子包到临时文件并暂存（ApplyRestore 消费后清理）；
//  3. 统计与目标位置的冲突项：sessions/plugins 与 DSH_HOME 下对应位置比对，
//     files 与用户所选解压位置比对。
//
// 冲突 >0 时前端弹「检测到冲突，是否覆盖」；随后调 ApplyRestore(kind, overwrite)。
func (a *App) PreviewRestore(kind string) RestorePreview {
	pv := RestorePreview{}
	if importZipPath == "" {
		pv.Error = "尚未选择导出压缩包"
		return pv
	}
	var target *importItem
	for i := range importItems {
		if importItems[i].Kind == kind {
			target = &importItems[i]
			break
		}
	}
	if target == nil {
		pv.Error = "导出包中没有可恢复的该项"
		return pv
	}
	filesDest := ""
	if kind == "files" {
		p, err := wruntime.OpenDirectoryDialog(appCtx, wruntime.OpenDialogOptions{Title: "选择解压位置"})
		if err != nil || p == "" {
			pv.Canceled = true
			return pv
		}
		filesDest = p
	}
	innerPath, cln, err := extractInnerZip(importZipPath, target.Zip)
	if err != nil {
		pv.Error = "解出恢复内容失败：" + err.Error()
		return pv
	}
	pendingRestore.mu.Lock()
	if pendingRestore.innerCln != nil {
		pendingRestore.innerCln() // 清理上一次未消费的残留临时文件
	}
	pendingRestore.kind = kind
	pendingRestore.innerZip = innerPath
	pendingRestore.innerCln = cln
	pendingRestore.filesDest = filesDest
	pendingRestore.mu.Unlock()
	logUI("预览恢复导入项", fmt.Sprintf("kind=%s", kind))

	var n int
	var tops []string
	if kind == "files" {
		n, tops, err = topDirConflicts(innerPath, filesDest)
	} else {
		n, err = countRestoreConflicts(kind, innerPath)
		if err == nil && n > 0 {
			if ct, cerr := conflictTops(kind, innerPath); cerr == nil {
				for _, t := range ct {
					tops = append(tops, t)
				}
			}
		}
	}
	if err != nil {
		pv.Error = "检测冲突失败：" + err.Error()
		return pv
	}
	if len(tops) > 5 {
		tops = tops[:5]
	}
	pv.Conflicts = n
	pv.Conflict = n > 0
	pv.Tops = tops
	log.Printf("import preview result: kind=%s conflicts=%d tops=%v err=%v", kind, n, tops, err)
	return pv
}

// ApplyRestore 执行恢复（须先 PreviewRestore 同 kind 成功）。
// overwrite=true 覆盖冲突项（冲突顶层先改名备份，失败/取消回滚）；false 跳过已有。
// sessions/plugins 恢复前暂停后台服务、完成后自动重新拉起并刷新状态；
// 插件恢复成功后把源 profile 的 dependencies/bundles 合并写回目标 profile，使插件被 harness 识别；
// 合并后对本地链接依赖做可用性改写、pnpm 对齐失败时按依赖摘除重试一次（跨机恢复硬失败自愈）。
// 任务期间占用恢复槽（其余「恢复」请求被跳过）；CancelRestore 可请求中断解压并自动回退。
// 进度与结果通过事件 import:progress / import:done 推送（done 含 ok/error/canceled/note）。
func (a *App) ApplyRestore(kind string, overwrite bool) {
	logUI("恢复导入项", fmt.Sprintf("kind=%s overwrite=%v", kind, overwrite))
	if ok, why := importEnqueue(kind, overwrite); !ok {
		logUI("恢复导入项被跳过", why)
		if appCtx != nil {
			wruntime.EventsEmit(appCtx, "import:done", map[string]interface{}{"kind": kind, "error": why})
		}
	}
}

// CancelRestore 取消指定 kind 的恢复任务（每行独立取消）。解压/对齐阶段在检查点响应
// （对齐中的 pnpm 立即终止进程树）；已进入（共享）自愈阶段时请求被忽略——不可中断。
// 返回：ok=已受理；healing=自愈阶段不可取消；idle=无该 kind 任务。
func (a *App) CancelRestore(kind string) string {
	return importCancelKind(kind)
}

// ==================== 杂项 ====================

// ---------- Web UI 访问链接（帮助页） ----------

// webTokenRe 匹配 dsh web 启动时打印的访问 URL（含最新鉴权 token）。
var webTokenRe = regexp.MustCompile(`(?m)dsh web:\s*(https?://\S+)`)

// serverTokenURL 本进程最近一次启动服务时捕获到的访问链接（含该次启动的新 token）。
// dsh web 每次启动都会换新 token，而日志轮转可能把 "dsh web:" 行挤出扫描窗口（基础文件 +
// .1 各尾 512KB），故启动后定点捕获缓存；取用时缓存优先、日志扫描兜底。killServer 清空
// （服务已停，旧链接的令牌不再对应当前服务）。
var (
	serverTokenMu  sync.Mutex
	serverTokenURL string
)

func setServerTokenURL(u string) {
	serverTokenMu.Lock()
	serverTokenURL = u
	serverTokenMu.Unlock()
}

func startedTokenURL() string {
	serverTokenMu.Lock()
	defer serverTokenMu.Unlock()
	return serverTokenURL
}

// logSizeOrZero 统一日志当前长度（不存在返回 0）：startServer 启动前记录，
// 供 captureStartedTokenURL 只解析本次启动之后写入的输出。
func logSizeOrZero() int64 {
	if st, err := os.Stat(unifiedLogPath()); err == nil {
		return st.Size()
	}
	return 0
}

// ---------- 访问链接持久化（"托盘沿用已在运行的服务"场景） ----------
// 该场景（上次退出保留服务 / 重启电脑后服务仍在跑）下本进程没有拉起服务、日志里也没有
// 令牌行——把上次捕获到的链接存到配置目录的小文件里，下次启动校验通过即可继续使用
// （服务进程未变时令牌依然有效）。

// webTokenState 访问链接缓存文件的持久化形态。
type webTokenState struct {
	URL  string `json:"url"`
	Port int    `json:"port"`
}

// webTokenStateFile 缓存文件路径覆盖（测试用；空 = 按配置目录解析）。
var webTokenStateFile string

// webTokenStatePath 访问链接缓存文件：与应用配置同目录的独立小文件
// （config.json 会被多处整份覆盖写，状态放这里互不干扰）。
func webTokenStatePath() string {
	if webTokenStateFile != "" {
		return webTokenStateFile
	}
	p := configFilePath()
	if p == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(p), "web-token.json")
}

// persistTokenURL 记录本程序启动服务时捕获的带令牌链接（供下次沿用已在运行的服务时复用）。
func persistTokenURL(u string) {
	p := webTokenStatePath()
	if p == "" || u == "" {
		return
	}
	data, err := json.Marshal(webTokenState{URL: u, Port: port})
	if err != nil {
		return
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return
	}
	_ = os.WriteFile(p, data, 0o600)
}

// persistedTokenURL 读取上次记录的链接：端口与当前（或本进程最后启动）端口不一致时视为失效并清除。
func persistedTokenURL() string {
	p := webTokenStatePath()
	if p == "" {
		return ""
	}
	data, err := os.ReadFile(p)
	if err != nil {
		return ""
	}
	var st webTokenState
	if json.Unmarshal(data, &st) != nil || st.URL == "" {
		return ""
	}
	if st.Port != port && st.Port != serverStartedPort {
		clearPersistedTokenURL() // 端口已改：旧链接指向别的端口，不再复用
		return ""
	}
	return st.URL
}

// clearPersistedTokenURL 删除访问链接缓存（服务已停或令牌已失效）。
func clearPersistedTokenURL() {
	if p := webTokenStatePath(); p != "" {
		_ = os.Remove(p)
	}
}

// clearPersistedTokenURLIf 仅当缓存里仍是 url 这一条时才删除：避免清掉并发写入的新链接
// （启动沿用校验与「本进程拉起服务」的捕获可能同时发生）。
func clearPersistedTokenURLIf(url string) {
	p := webTokenStatePath()
	if p == "" {
		return
	}
	data, err := os.ReadFile(p)
	if err != nil {
		return
	}
	var st webTokenState
	if json.Unmarshal(data, &st) != nil || st.URL != url {
		return
	}
	_ = os.Remove(p)
}

// ---------- 访问链接校验 ----------

// tokenURLVerdict 访问链接的校验结论。
type tokenURLVerdict int

const (
	tokenURLUnknown tokenURLVerdict = iota // 无法判定（未运行/网络失败/超时/异常响应）
	tokenURLValid                          // 令牌有效（303 跳回 / 或 200）
	tokenURLStale                          // 明确失效（401/403：令牌已随服务重启轮换）
)

// tokenURLCheckClient 校验用 HTTP 客户端：不跟随重定向（令牌匹配时服务端返回 303 跳回 /）。
var tokenURLCheckClient = func() *http.Client {
	c := newHTTPClient(4 * time.Second)
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return c
}()

// verifyTokenURL 用一次不带 cookie 的根请求校验带令牌链接：303/200 视为有效，401/403 视为
// 已失效，其余（连接失败/超时/5xx）无法判定——只有明确失效才清除缓存，避免服务尚未就绪时误删。
func verifyTokenURL(u string) tokenURLVerdict {
	req, err := http.NewRequest(http.MethodGet, u, nil)
	if err != nil {
		return tokenURLUnknown
	}
	resp, err := tokenURLCheckClient.Do(req)
	if err != nil {
		return tokenURLUnknown
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096)) // 读完小响应体，便于连接复用
	switch resp.StatusCode {
	case http.StatusSeeOther, http.StatusOK:
		return tokenURLValid
	case http.StatusUnauthorized, http.StatusForbidden:
		return tokenURLStale
	default:
		return tokenURLUnknown
	}
}

// adoptPersistedTokenURL 启动后复用上次记录的访问链接：等服务就绪后校验，令牌有效才写入内存
// 缓存（帮助页「复制访问链接」据此恢复可用），明确失效则清除缓存文件。最多等待 20s。
func adoptPersistedTokenURL() bool {
	if shotMode {
		return false
	}
	cand := persistedTokenURL()
	if cand == "" {
		return false
	}
	deadline := time.Now().Add(20 * time.Second)
	for {
		switch verifyTokenURL(cand) {
		case tokenURLValid:
			setServerTokenURL(cand)
			logInfo("app", "沿用上次记录的 Web UI 访问链接（服务由先前进程启动，令牌仍有效）")
			return true
		case tokenURLStale:
			clearPersistedTokenURLIf(cand)
			logInfo("app", "上次记录的 Web UI 访问链接已失效（令牌随服务重启轮换），已清除")
			return false
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(700 * time.Millisecond)
	}
}

// findLatestTokenURL 在单个日志文件里取最新一条 dsh web 访问链接：最多读尾 512KB；
// after > 0 时只解析该偏移之后的内容（启动后定点捕获用，避免把上一条旧 token 日志当成本次
// 启动结果）；文件被轮转/截断（长度小于 after）时从头再扫。读不到返回 ("", false)。
func findLatestTokenURL(path string, after int64) (string, bool) {
	f, err := os.Open(path)
	if err != nil {
		return "", false
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return "", false
	}
	size := st.Size()
	if after > size {
		after = 0 // 文件被轮转/截断：从头再扫
	}
	start := int64(0)
	if size > 512*1024 {
		start = size - 512*1024
	}
	if after > start {
		start = after
	}
	if start >= size {
		return "", false
	}
	if _, err := f.Seek(start, io.SeekStart); err != nil {
		return "", false
	}
	b, err := io.ReadAll(f)
	if err != nil {
		return "", false
	}
	ms := webTokenRe.FindAllSubmatch(b, -1)
	if len(ms) == 0 {
		return "", false
	}
	return string(ms[len(ms)-1][1]), true
}

// webTokenFound 当前是否存在带令牌的访问链接（帮助页据此显示正常说明或警告）。
func webTokenFound() bool {
	if shotMode {
		return !shotHelpWarn // 截图/预览模式：默认按正常态渲染（链接为脱敏演示值）；=warn 时强制警告态
	}
	if startedTokenURL() != "" {
		return true
	}
	if _, ok := findLatestTokenURL(unifiedLogPath(), 0); ok {
		return true
	}
	_, ok := findLatestTokenURL(unifiedLogPath()+".1", 0)
	return ok
}

// webTokenURL 取 dsh web 当前（带最新 token 的）URL：内存缓存（本进程启动时捕获）优先，
// 其次统一日志（含 .1 轮转档）尾部扫描，取不到回退不含 token 的基础地址 webURL。
func webTokenURL() string {
	if shotMode {
		if shotHelpWarn {
			return webURL // 预览警告态：不给演示令牌，避免"打开"落到 401 演示链接
		}
		return shotTokenURL()
	}
	if u := startedTokenURL(); u != "" {
		return u
	}
	if u, ok := findLatestTokenURL(unifiedLogPath(), 0); ok {
		return u
	}
	if u, ok := findLatestTokenURL(unifiedLogPath()+".1", 0); ok {
		return u
	}
	return webURL
}

// shotTokenURL 截图模式的脱敏演示访问链接（token 为占位值，不泄露真实令牌）。
func shotTokenURL() string {
	return fmt.Sprintf("http://127.0.0.1:%d/?token=demo", port)
}

// captureStartedTokenURL 启动服务后定点捕获本次打印的访问链接：每 300ms 扫一次日志新增
// 部分，最多 30s（首次启动打印较慢）——命中即写入缓存。捕获不到不报错：取用时回退全量
// 日志扫描，前端据 TokenFound 显示警告与解除指引。
//
// 服务输出先落 server.log、再由托盘 tail 并回统一日志（见 server_log.go），因此优先直接读
// server.log（权威来源、不依赖 tail 时序），读不到再回退统一日志。serverFrom 是 spawn 前的
// server.log 长度（由 startServer 传入），只解析本次启动之后写入的输出。
func captureStartedTokenURL(from, serverFrom int64) {
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if p := serverLogPath(); p != "" {
			if u, ok := findLatestTokenURL(p, serverFrom); ok {
				setServerTokenURL(u)
				persistTokenURL(u)
				return
			}
		}
		if u, ok := findLatestTokenURL(unifiedLogPath(), from); ok {
			setServerTokenURL(u)
			persistTokenURL(u) // 记到配置目录：下次若沿用已在运行的服务，可直接复用
			return
		}
		time.Sleep(300 * time.Millisecond)
	}
}

// WebTokenURL 帮助页「复制访问链接」用：返回当前可直接打开的访问链接（含最新令牌）。
// 未找到令牌链接（服务由 systray 之外启动、日志轮转丢失令牌行）返回空串——前端据此禁用
// 复制按钮并显示警告。截图模式返回脱敏演示链接（DSH_SYSTRAY_SHOT_HELP=warn 时为警告态）。
func (a *App) WebTokenURL() string {
	if shotMode {
		if shotHelpWarn {
			return ""
		}
		return shotTokenURL()
	}
	if !webTokenFound() {
		return ""
	}
	return webTokenURL()
}

// OpenWebUI 打开 harness Web 界面（带最新鉴权 token，兼容“修改端口未重启/自愈重启后
// token 轮换”两个窗口期）。
func (a *App) OpenWebUI() {
	if running, _, _ := resolveRunningService(); running {
		openBrowser(webTokenURL())
	}
}

// projectPages 帮助页可打开的项目页面白名单：前端只传键名，URL 由 Go 侧决定，
// 避免网页内容通过绑定注入任意地址交给系统浏览器打开。
var projectPages = map[string]string{
	"home":     "https://refyon.github.io/dsh-systray/",
	"repo":     "https://github.com/refyon/dsh-systray",
	"releases": "https://github.com/refyon/dsh-systray/releases/latest",
	"issues":   "https://github.com/refyon/dsh-systray/issues/new/choose",
}

// OpenProjectPage 帮助页打开项目页面（项目主页 / 仓库 / 发布 / 新建 issue）。
// 键名不在白名单内直接忽略（不报错：前端写错键不该弹提示打断用户）。
func (a *App) OpenProjectPage(key string) {
	u, ok := projectPages[key]
	if !ok {
		return
	}
	logUI("打开项目页面", key)
	openBrowser(u)
}

// PickHarnessDir 让用户选择 harness 源码/安装目录。
// 防重复弹窗：选择窗口打开期间再次点击直接返回空（不新开窗口）。
var harnessPickBusy atomic.Bool

func (a *App) PickHarnessDir() string {
	if !harnessPickBusy.CompareAndSwap(false, true) {
		return ""
	}
	defer harnessPickBusy.Store(false)
	logUI("打开 Harness 目录选择窗口", "")
	return pickHarnessDir("选择 DeepSeek Harness 目录", harnessDir)
}

// OpenLogDir 打开日志目录（资源管理器/Finder）。
func (a *App) OpenLogDir() {
	openLogDir()
}

// openLogDir 打开统一日志目录（设置页「日志」入口与「端口不可用」弹窗的「打开日志」按钮共用）。
func openLogDir() {
	if logDir == "" {
		return
	}
	logUI("打开日志目录", logDir)
	openDir(logDir)
}

// HideWindow 前端请求隐藏窗口（如 splash 完成按钮）。存在待应用插件变更时先询问是否立即应用
// （与窗口 X 关闭同一语义，见 main.go onBeforeClose）。
func (a *App) HideWindow() {
	if askApplyPendingBeforeHide() {
		return // 已受理应用：窗口由应用流程的 splash 收尾时隐藏
	}
	hideMainWindow()
}

// askApplyPendingBeforeHide 隐藏/关闭设置窗口前的「待应用变更」询问：返回 true 表示用户选择
// 立即应用（调用方不要再隐藏窗口，交由批处理 splash 收尾时隐藏）。
func askApplyPendingBeforeHide() bool {
	if shotMode || appCtx == nil {
		return false
	}
	total := pendingChangeCount()
	if total == 0 || pluginBatchRunning() || pendingApplyActive.Load() {
		return false
	}
	harnessKind := ""
	if h := pendingHarnessSnapshot(); h != nil && h.Mode == launchTargetDesktop {
		harnessKind = launchTargetDesktop
	} else if pendingHarnessCount() > 0 {
		harnessKind = accountPluginProfile
	}
	if !askApplyPendingChanges(total, harnessKind) {
		return false
	}
	packageOps := pluginPendingHasPackageOps() || pendingHarnessCount() > 0
	ok, why := pendingApplyStart()
	if !ok && why != "" {
		showMessageBox(why, appName)
		return false
	}
	// 全为记录类变更：应用不产生进度窗口，直接隐藏即可（有包操作时由批处理 splash 收尾隐藏）。
	return ok && packageOps
}

// GetShotPage 调试用：DSH_SYSTRAY_SHOT_PAGE 指定启动后直接显示的页面（截图/预览）。
func (a *App) GetShotPage() string {
	return os.Getenv("DSH_SYSTRAY_SHOT_PAGE")
}

// GetShotScroll 调试用：DSH_SYSTRAY_SHOT_SCROLL 指定截图时内容区的滚动量
// （"bottom"=滚到底部；正整数=像素；空=不滚动）。
func (a *App) GetShotScroll() string {
	return os.Getenv("DSH_SYSTRAY_SHOT_SCROLL")
}

// homeDownloads 返回系统下载目录。
// 优先使用平台层解析的真实「下载」位置（Windows 走 Known Folder，避免 OneDrive/重定向
// 导致导出包落到空壳目录或 %TEMP% 而找不到）；依次回退 ~/Downloads → 系统临时目录。
func homeDownloads() string {
	if d := downloadsDir(); d != "" {
		if st, err := os.Stat(d); err == nil && st.IsDir() {
			return d
		}
	}
	if home, err := os.UserHomeDir(); err == nil {
		p := filepath.Join(home, "Downloads")
		if st, err := os.Stat(p); err == nil && st.IsDir() {
			return p
		}
	}
	return os.TempDir()
}

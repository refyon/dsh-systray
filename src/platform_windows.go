//go:build windows

package main

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"

	"dsh-systray/internal/systray"
)

// detectSystemLang 系统 UI 语言检测（Windows）：GetUserDefaultUILanguage 返回 LANGID，
// 主语言 ID = LANGID & 0x3FF，中文主语言 ID 为 0x04；仅区分 zh / en。
func detectSystemLang() string {
	k32 := syscall.NewLazyDLL("kernel32.dll")
	if p := k32.NewProc("GetUserDefaultUILanguage"); p != nil {
		if r, _, _ := p.Call(); r != 0 {
			if r&0x3FF == 0x04 { // LANG_CHINESE
				return "zh"
			}
			return "en"
		}
	}
	return "zh"
}

//go:embed bootstrap/install-prereqs.ps1
var installScript []byte

// notoSansSCFamily / notoSansSCURLs / notoSansSCFontDir / downloadNotoSansSC 定义在 updater.go（跨平台共享）。

// isNotoSansSCAvailable 判断系统能否解析 "Noto Sans SC" 字体。
func isNotoSansSCAvailable() bool {
	face, _ := syscall.UTF16PtrFromString(notoSansSCFamily)
	h, _, _ := pCreateFontW.Call(16, 0, 0, 0, 400, 0, 0, 0, defaultCharset, 0, 0, cleartypeQual, 0, uintptr(unsafe.Pointer(face)))
	if h == 0 {
		return false
	}
	dc, _, _ := pGetDC.Call(0)
	if dc == 0 {
		pDeleteObject.Call(h)
		return false
	}
	old, _, _ := pSelectObject.Call(dc, h)
	var buf [64]uint16
	n, _, _ := pGetTextFaceW.Call(dc, 64, uintptr(unsafe.Pointer(&buf[0])))
	pSelectObject.Call(dc, old)
	pReleaseDC.Call(0, dc)
	pDeleteObject.Call(h)
	return n > 0 && strings.EqualFold(syscall.UTF16ToString(buf[:n]), notoSansSCFamily)
}

// ensureNotoSansSC 启动时确保 Noto Sans SC 可用：已装→直接用；未装→下载到用户目录并(会话级)注册，
// 失败则回退系统默认字体。仅注册到当前会话（FR_PRIVATE），不写系统、无需管理员。
// onStatus 可选：用于进度窗口同步阶段/下载进度（text 为空表示无字面文本更新）。
func ensureNotoSansSC(onStatus func(text string, pct float64)) {
	logf := func(s string) { log.Print(s) }
	if isNotoSansSCAvailable() {
		logf("noto sans sc available")
		progress(onStatus, "", 1)
		return
	}
	dir := notoSansSCFontDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		logf("noto sans font dir create failed: " + err.Error())
		progress(onStatus, "", 0)
		return
	}
	fontPath := filepath.Join(dir, "NotoSansSC-VF.ttf")
	if _, err := os.Stat(fontPath); err != nil {
		logf("noto sans sc not installed; downloading ...")
		progress(onStatus, "正在下载 UI 字体…", 0)
		if err := downloadNotoSansSC(fontPath, func(p float64) {
			progress(onStatus, "正在下载 UI 字体…", p)
		}); err != nil {
			logf("noto sans sc download failed: " + err.Error() + "; using system font")
			progress(onStatus, "", 0)
			return
		}
	}
	pp, _ := syscall.UTF16PtrFromString(fontPath)
	res, _, _ := pAddFontResourceExW.Call(uintptr(unsafe.Pointer(pp)), 0x10 /* FR_PRIVATE */, 0)
	if res == 0 {
		logf("noto sans sc register failed; using system font")
	} else {
		logf("noto sans sc registered from " + fontPath)
	}
	progress(onStatus, "", 1)
}

const (
	registryPath = `HKCU\Software\Microsoft\Windows\CurrentVersion\Run`
	registryName = `DeepSeekHarness`
	mutexName    = `Local\dsh-systray-single-instance`
	// postUpdateEnv 更新后重启的新进程环境变量标记：允许其接管（旧实例正退出）。
	postUpdateEnv = `DSH_SYSTRAY_POST_UPDATE`
	// registryPersonalizeKey 系统主题个性化键：SystemUsesLightTheme=1 浅色任务栏，0 深色任务栏。
	registryPersonalizeKey = `Software\Microsoft\Windows\CurrentVersion\Themes\Personalize`
)

var serverCmd *exec.Cmd

// processExecutionContext 返回当前进程的执行上下文，用于启动日志与托盘失败诊断：
// 完整性级别（High=已提权 / Medium=标准用户）+ 会话号 + 令牌用户 SID。
//
// 用途：托盘注册（RegisterClassEx/CreateWindowEx/Shell_NotifyIcon）失败时会返回
// Access is denied，而"是否被提权""是否与资源管理器同会话"正是两个常见诱因。把这两项
// 钉进启动日志，就能一眼对照"能起来的那次"与"起不来的那次"差在哪里（2026-09-24 现场）。
// 用 golang.org/x/sys/windows：它已随 Wails 进入依赖树（go.mod indirect），
// 标准库 syscall 在这版 Go 上没有 OpenProcessToken/TokenIntegrityLevel 的可用封装。
func processExecutionContext() string {
	level := "unknown"
	user := "unknown"
	if h, err := windows.OpenCurrentProcessToken(); err == nil {
		defer h.Close()
		if tu, err := h.GetTokenUser(); err == nil && tu != nil && tu.User.Sid != nil {
			user = tu.User.Sid.String()
		}
		if rid, err := tokenIntegrityLevel(h); err == nil {
			switch {
			case rid >= 0x4000:
				level = "System"
			case rid >= 0x3000:
				level = "High(已提权)"
			case rid >= 0x2000:
				level = "Medium(标准)"
			default:
				level = "Low"
			}
		}
	}

	session := "?"
	var sid uint32
	if err := windows.ProcessIdToSessionId(uint32(os.Getpid()), &sid); err == nil {
		session = strconv.FormatUint(uint64(sid), 10)
	}
	return "integrity=" + level + " session=" + session + " user=" + user
}

// tokenIntegrityLevel 读取令牌完整性级别 RID。x/sys 没有 GetTokenIntegrityLevel 封装，
// 用 GetTokenInformation(TokenIntegrityLevel) 取缓冲区：TOKEN_INTEGRITY_LEVEL 结构体
// 之后紧跟 SID，最后一个子权威即级别 RID（0x2000=Medium、0x3000=High、0x4000=System）。
func tokenIntegrityLevel(h windows.Token) (uint32, error) {
	var n uint32
	// 先探长度（预期返回 ERROR_INSUFFICIENT_BUFFER）
	_ = windows.GetTokenInformation(h, windows.TokenIntegrityLevel, nil, 0, &n)
	if n == 0 {
		n = 64
	}
	buf := make([]byte, n)
	if err := windows.GetTokenInformation(h, windows.TokenIntegrityLevel, &buf[0], n, &n); err != nil {
		return 0, err
	}
	sid := (*windows.SIDAndAttributes)(unsafe.Pointer(&buf[0])).Sid
	if sid == nil || sid.SubAuthorityCount() == 0 {
		return 0, errors.New("token integrity level: empty SID")
	}
	return sid.SubAuthority(uint32(sid.SubAuthorityCount() - 1)), nil
}

// candidateHarnessDirs 探测候选：各盘符的 \deepseek-harness + 官方默认目录（用户主目录下）
// + 旧版私有目录（%LOCALAPPDATA%\Programs\dsh-systray-harness，仅迁移接管已存在部署）。
func candidateHarnessDirs() []string {
	var out []string
	for c := 'A'; c <= 'Z'; c++ {
		root := string(c) + ":\\"
		if _, err := os.Stat(root); err != nil {
			continue
		}
		out = append(out, filepath.Join(root, "deepseek-harness"))
	}
	out = append(out, defaultHarnessDir())
	if legacy := legacyHarnessDir(); legacy != "" && !strings.EqualFold(legacy, defaultHarnessDir()) {
		out = append(out, legacy)
	}
	return out
}

// defaultHarnessDir 默认 harness 部署目录：官方 deepseek-harness 惯例位置（用户主目录下，
// 与 macOS 及官方 npx/源码部署语义一致）。旧版私有目录不再作为新部署默认。
func defaultHarnessDir() string {
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, "deepseek-harness")
	}
	return filepath.Join(os.TempDir(), "deepseek-harness")
}

// legacyHarnessDir 旧版本默认部署目录（%LOCALAPPDATA%\Programs\dsh-systray-harness）。
// 仅用于探测并接管旧版已部署的环境，避免老用户升级后被误判未部署而重新安装。
func legacyHarnessDir() string {
	base := os.Getenv("LOCALAPPDATA")
	if base == "" {
		if home, err := os.UserHomeDir(); err == nil {
			base = home
		} else {
			base = os.TempDir()
		}
	}
	return filepath.Join(base, "Programs", "dsh-systray-harness")
}

// winNodeVersion 便携 Node 版本（与镜像 URL 拼接；与 macOS 便携运行时一致）。
const winNodeVersion = "v24.9.0"

// winNodeURLs Node.js Windows 便携包下载地址（多镜像；DSH_NODE_MIRROR 可固定单一来源）。
func winNodeURLs() []string {
	file := winNodeVersion + "/node-" + winNodeVersion + "-win-x64.zip"
	out := make([]string, 0, len(nodeDistBases()))
	for _, b := range nodeDistBases() {
		out = append(out, b+"/"+file)
	}
	return out
}

// ---- 便携运行环境（无管理员权限、无窗口、后台静默） ----

func runtimeDir() string {
	base := os.Getenv("LOCALAPPDATA")
	if base == "" {
		base = os.TempDir()
	}
	return filepath.Join(base, "Programs", "dsh-systray-runtime")
}

func nodeDir() string { return filepath.Join(runtimeDir(), "node") }
func nodeExe() string { return filepath.Join(nodeDir(), "node.exe") }
func pnpmExe() string { return filepath.Join(runtimeDir(), "pnpm.cmd") }

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func nodeAvailable() bool {
	if fileExists(nodeExe()) {
		return true
	}
	_, err := exec.LookPath("node")
	return err == nil
}

func pnpmAvailable() bool {
	if fileExists(pnpmExe()) {
		return true
	}
	_, err := exec.LookPath("pnpm")
	return err == nil
}

// nodeCmd / pnpmCmd 优先返回便携运行时路径，其次系统 PATH。
func nodeCmd() string {
	if fileExists(nodeExe()) {
		return nodeExe()
	}
	return "node"
}

func pnpmCmd() string {
	if fileExists(pnpmExe()) {
		return pnpmExe()
	}
	return "pnpm"
}

func runtimeOK() bool { return nodeAvailable() && pnpmAvailable() }

// hideCmdWindow 隐藏子进程窗口（win32 GUI 应用无控制台，避免闪窗）。
func hideCmdWindow(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: 0x08000000, // CREATE_NO_WINDOW
	}
}

// refreshEnvPath 把便携运行时加入当前进程 PATH 并持久化到用户 PATH（无需管理员）。
// 便携运行时不存在（系统已有 node/pnpm）时不做任何事。
// nodeDir 与 runtimeDir 都持久化：只持久化 runtimeDir 时，npm 生成的 pnpm.cmd shim
// 会在新终端因找不到 node（node.exe 位于 nodeDir 子目录、不在 PATH）而失败，
// 用户终端也就无法直接运行 npx / pnpm 官方 dsh 命令（如安装插件）。
func refreshEnvPath() {
	if !fileExists(nodeExe()) {
		return // 无便携运行时，无需持久化
	}
	dirs := []string{nodeDir(), runtimeDir()}
	cur := os.Getenv("PATH")
	lower := strings.ToLower(cur)
	for _, d := range dirs {
		if !strings.Contains(lower, strings.ToLower(d)) {
			cur = d + ";" + cur
		}
	}
	os.Setenv("PATH", cur)
	esc := strings.ReplaceAll
	ps := fmt.Sprintf("$d=@('%s','%s');", esc(nodeDir(), "'", "''"), esc(runtimeDir(), "'", "''"))
	ps += "$p=[Environment]::GetEnvironmentVariable('Path','User');if($null -eq $p){$p=''};"
	ps += "foreach($x in $d){if($p.ToLower().IndexOf($x.ToLower()) -lt 0){$p=$x+';'+$p}};"
	ps += "[Environment]::SetEnvironmentVariable('Path',$p,'User')"
	runHidden("powershell", "-NoProfile", "-WindowStyle", "Hidden", "-Command", ps)
}

// downloadFile 带进度回调的下载。
func downloadFile(url, dest string, splash *SplashState, from, to float64) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	out, err := os.Create(dest)
	if err != nil {
		return err
	}
	defer out.Close()
	buf := make([]byte, 256*1024)
	var done int64
	total := resp.ContentLength
	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			if _, werr := out.Write(buf[:n]); werr != nil {
				return werr
			}
			done += int64(n)
			if splash != nil && total > 0 {
				pct := float64(done) / float64(total)
				splash.Update(fmt.Sprintf("正在下载 Node.js 运行时（%.0f%%）…", pct*100), from+(to-from)*pct)
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return rerr
		}
	}
	return nil
}

func extractZip(zipPath, destDir string) error {
	cmd := exec.Command("tar", "-xf", zipPath, "-C", destDir)
	hideCmdWindow(cmd)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%w: %s", err, string(out))
	}
	return nil
}

// ensureRuntime 下载便携 Node.js + 安装 pnpm（后台静默，无 UAC；Node/pnpm 均多镜像自动切换）。
func ensureRuntime(splash *SplashState) error {
	if err := os.MkdirAll(runtimeDir(), 0o755); err != nil {
		return err
	}
	if !nodeAvailable() {
		zipPath := filepath.Join(runtimeDir(), "node.zip")
		urls := winNodeURLs()
		err := mirrorDownload(urls, zipPath, "Node.js", 6*time.Minute, func(host string, pct float64) {
			splash.Update(fmt.Sprintf("正在下载 Node.js 运行时（来源：%s，%.0f%%）…", host, pct*100),
				0.10+0.12*pct)
		})
		if err != nil {
			return err
		}
		splash.Update(T("正在解压 Node.js 运行时…"), 0.24)
		if err := extractZip(zipPath, runtimeDir()); err != nil {
			return fmt.Errorf("解压 Node.js 失败：%w", err)
		}
		_ = os.Remove(zipPath)
		src := filepath.Join(runtimeDir(), "node-"+winNodeVersion+"-win-x64")
		if err := os.Rename(src, nodeDir()); err != nil && !fileExists(nodeExe()) {
			return fmt.Errorf("整理 Node.js 目录失败：%w", err)
		}
	}
	if !pnpmAvailable() {
		npm := filepath.Join(nodeDir(), "npm.cmd")
		registries := npmRegistryBases()
		var errs []string
		for i, reg := range registries {
			splash.Update(fmt.Sprintf("正在安装 pnpm 包管理器（registry %d/%d：%s）…",
				i+1, len(registries), urlHost(reg)), 0.26)
			ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
			cmd := exec.CommandContext(ctx, npm, "install", "-g", "pnpm@10.34.5", "--prefix", runtimeDir(), "--loglevel", "error")
			cmd.Env = append(os.Environ(),
				"npm_config_registry="+reg,
				"npm_config_fetch_timeout=20000", // 单次 fetch 20s 即失败（npm 默认 5 分钟挂起会“假超时”）
				"npm_config_fetch_retries=1",
				"npm_config_fetch_retry_mintimeout=1000",
				"npm_config_fetch_retry_maxtimeout=10000")
			hideCmdWindow(cmd)
			w := newModuleLogWriter("install")
			cmd.Stdout = w
			cmd.Stderr = w
			err := cmd.Run()
			w.Flush()
			cancel()
			if err == nil {
				break
			}
			log.Printf("pnpm install via registry %q failed: %v", reg, err)
			errs = append(errs, fmt.Sprintf("%s: %v", reg, err))
		}
		if len(errs) == len(registries) {
			return fmt.Errorf("安装 pnpm 失败（已尝试 %d 个 registry）：%s（日志：%s）",
				len(registries), strings.Join(errs, "；"), unifiedLogPath())
		}
	}
	splash.Update(T("运行环境就绪"), 0.30)
	return nil
}

type browseInfoW struct {
	hwndOwner      uintptr
	pidlRoot       uintptr
	pszDisplayName *uint16
	lpszTitle      *uint16
	ulFlags        uint32
	lpfn           uintptr
	lParam         uintptr
	iImage         int32
}

// wailsMainHWND 定位 Wails 设置主窗口的 HWND：遍历顶层窗口取本进程的可见窗口。
// 找不到（如主窗口隐藏、仅托盘常驻）返回 0，调用方不设 owner 维持旧行为。
// 注意：HWND 只在「当前可见」时返回，不能用来判断窗口是否已打开——那个用 mainWindowVisible。
func wailsMainHWND() uintptr { return findProcessTopWindow(true) }

// mainWindowVisible 设置主窗口当前是否可见（被其它窗口遮挡、最小化都仍算可见）。
// 用途见 main.go showMainWindow：窗口已开着时托盘「设置」只置前、不重载内容。
// 与 wailsMainHWND 同源：都取「本进程当前可见的顶层窗口」。
func mainWindowVisible() bool { return wailsMainHWND() != 0 }

// findProcessTopWindow 遍历本进程顶层窗口：onlyVisible=true 时只认可见窗口。
func findProcessTopWindow(onlyVisible bool) uintptr {
	modUser32 := syscall.NewLazyDLL("user32.dll")
	pEnumWindows := modUser32.NewProc("EnumWindows")
	pIsWindowVisible := modUser32.NewProc("IsWindowVisible")
	pid := uintptr(os.Getpid())
	var found uintptr
	cb := syscall.NewCallback(func(hwnd, _ uintptr) uintptr {
		if found != 0 {
			return 0 // 已找到：停止枚举
		}
		var procID uintptr
		pGetWindowThreadProcessId.Call(hwnd, uintptr(unsafe.Pointer(&procID)))
		if procID != pid {
			return 1
		}
		vis, _, _ := pIsWindowVisible.Call(hwnd)
		if !onlyVisible || vis != 0 {
			found = hwnd
			return 0
		}
		return 1
	})
	pEnumWindows.Call(cb, 0)
	return found
}

// ensureMainWindowForeground 把 Wails 设置主窗口带到前台（托盘「设置」等场景，
// 仅 WindowShow 可能不置前导致用户以为没反应）。规则：所有弹窗/置前场景必须调用。
func ensureMainWindowForeground() {
	forceForeground(wailsMainHWND())
}

// pickHarnessDir 弹出目录选择对话框（经典 SHBrowseForFolderW，无需 COM 初始化），返回用户选择的目录；取消返回 ""。
// owner 设为 Wails 主窗口，使对话框模态于设置窗口之上并自动前台（需求：所有弹窗必须置前）。
func pickHarnessDir(title, initial string) string {
	modShell32 := syscall.NewLazyDLL("shell32.dll")
	browse := modShell32.NewProc("SHBrowseForFolderW")
	getPath := modShell32.NewProc("SHGetPathFromIDListW")
	free := syscall.NewLazyDLL("ole32.dll").NewProc("CoTaskMemFree")

	titlePtr, _ := syscall.UTF16PtrFromString(title)
	var display [260]uint16
	bi := browseInfoW{
		hwndOwner:      wailsMainHWND(), // 模态于主窗口，保证自动前台
		lpszTitle:      titlePtr,
		pszDisplayName: &display[0],
		ulFlags:        0x0001 | 0x0040, // BIF_RETURNONLYFSDIRS | BIF_NEWDIALOGSTYLE
	}
	pidl, _, _ := browse.Call(uintptr(unsafe.Pointer(&bi)))
	if pidl == 0 {
		return ""
	}
	defer free.Call(pidl)

	var pathBuf [260]uint16
	if r, _, _ := getPath.Call(pidl, uintptr(unsafe.Pointer(&pathBuf[0]))); r == 0 {
		return ""
	}
	return syscall.UTF16ToString(pathBuf[:])
}

func trayIconData() []byte {
	// 启动即适配当前主题：浅色任务栏用深色鲸鱼，深色任务栏用浅色鲸鱼。
	if taskbarLight() {
		return iconDataDark
	}
	return iconData
}

// setTemplateIcon Windows 无需模板图标，占位实现。
func setTemplateIcon() {}

// startIconThemeWatch 监听系统主题变化（RegNotifyChangeKeyValue 事件驱动），
// 主题翻转时切换托盘图标配色（浅色任务栏 ↔ 深色任务栏）。
func startIconThemeWatch() {
	go func() {
		for {
			if !waitThemeChange(3 * time.Second) {
				// 通知失败或超时：短暂退避后重试，避免热循环。
				time.Sleep(3 * time.Second)
				continue
			}
			systray.SetIcon(trayIconData())
		}
	}()
}

// themeDWORD 读取主题注册表 DWORD 值；读取失败返回 (0, false)。
func themeDWORD(name string) (uint32, bool) {
	modAdvapi := syscall.NewLazyDLL("advapi32.dll")
	regOpenKeyEx := modAdvapi.NewProc("RegOpenKeyExW")
	regQueryValueEx := modAdvapi.NewProc("RegQueryValueExW")
	regCloseKey := modAdvapi.NewProc("RegCloseKey")

	subKey, _ := syscall.UTF16PtrFromString(registryPersonalizeKey)
	var hkey uintptr
	ret, _, _ := regOpenKeyEx.Call(uintptr(syscall.HKEY_CURRENT_USER), uintptr(unsafe.Pointer(subKey)), 0, 0x0001 /* KEY_QUERY_VALUE */, uintptr(unsafe.Pointer(&hkey)))
	if ret != 0 {
		return 0, false
	}
	defer regCloseKey.Call(hkey)

	valueName, _ := syscall.UTF16PtrFromString(name)
	var data uint32
	var size uint32 = 4
	ret, _, _ = regQueryValueEx.Call(hkey, uintptr(unsafe.Pointer(valueName)), 0, 0, uintptr(unsafe.Pointer(&data)), uintptr(unsafe.Pointer(&size)))
	if ret != 0 {
		return 0, false
	}
	return data, true
}

// taskbarLight 判断任务栏是否为浅色：优先 SystemUsesLightTheme，失败回退 AppsUseLightTheme；仍失败默认浅色。
func taskbarLight() bool {
	if v, ok := themeDWORD("SystemUsesLightTheme"); ok {
		return v == 1
	}
	if v, ok := themeDWORD("AppsUseLightTheme"); ok {
		return v == 1
	}
	return true
}

// waitThemeChange 阻塞等待主题相关注册表值变化（异步通知 + 事件 + 超时）；
// 返回 true 表示检测到变化（主题可能已翻转）。
func waitThemeChange(timeout time.Duration) bool {
	modAdvapi := syscall.NewLazyDLL("advapi32.dll")
	modKernel := syscall.NewLazyDLL("kernel32.dll")
	regOpenKeyEx := modAdvapi.NewProc("RegOpenKeyExW")
	regNotify := modAdvapi.NewProc("RegNotifyChangeKeyValue")
	regCloseKey := modAdvapi.NewProc("RegCloseKey")
	createEvent := modKernel.NewProc("CreateEventW")
	waitForSingleObject := modKernel.NewProc("WaitForSingleObject")
	closeHandle := modKernel.NewProc("CloseHandle")

	subKey, _ := syscall.UTF16PtrFromString(registryPersonalizeKey)
	var hkey uintptr
	const keyNotify = 0x0010 // KEY_NOTIFY
	ret, _, _ := regOpenKeyEx.Call(uintptr(syscall.HKEY_CURRENT_USER), uintptr(unsafe.Pointer(subKey)), 0, keyNotify, uintptr(unsafe.Pointer(&hkey)))
	if ret != 0 {
		return false
	}
	defer regCloseKey.Call(hkey)

	evt, _, _ := createEvent.Call(0, 0, 0, 0)
	if evt == 0 {
		return false
	}
	defer closeHandle.Call(evt)

	const regNotifyChangeLastSet = 0x00000004
	ret, _, _ = regNotify.Call(hkey, 0, regNotifyChangeLastSet, evt, 1) // fAsynchronous=TRUE
	if ret != 0 {
		return false
	}
	ms := uintptr(timeout / time.Millisecond)
	if ms <= 0 {
		ms = 3000
	}
	waitRet, _, _ := waitForSingleObject.Call(evt, ms)
	return waitRet == 0 // WAIT_OBJECT_0：事件已触发
}

func startServer() (bool, <-chan error) {
	// 防御性检查：目录必须存在，否则 cmd.Dir 指向无效目录会导致 fork 失败
	if !isNpmHarnessReady() {
		if _, err := os.Stat(filepath.Join(harnessDir, "package.json")); err != nil {
			log.Printf("harness not found at %s: %v", harnessDir, err)
			return false, nil
		}
	}

	var cmd *exec.Cmd
	// trustedHostArgs 把配置里声明的额外信任地址透传给 dsh web：手机经转发/隧道访问时，
	// /api 的 Host/Origin 栅栏只认 loopback 与这些声明（缺了它界面能开、对话 403）。
	trustedHostArgs := trustedHostFlags()
	if isNpmHarnessReady() {
		// npm 预构建产物：直接用 node 启动 @deepseek-ai/dsh 入口
		bin := filepath.Join(harnessDir, "node_modules", "@deepseek-ai", "dsh", "lib", "bin.js")
		args := append([]string{bin, "web", "--no-open", "--host", "127.0.0.1", "--port", strconv.Itoa(port)}, trustedHostArgs...)
		cmd = exec.Command(nodeCmd(), args...)
	} else {
		// 源码 checkout：pnpm dsh web
		args := append([]string{"dsh", "web", "--port", strconv.Itoa(port), "--no-open"}, trustedHostArgs...)
		cmd = exec.Command(pnpmCmd(), args...)
	}
	cmd.Dir = harnessDir
	hideCmdWindow(cmd)
	// 输出直接落到 server.log 的**真实文件句柄**（不是管道，见 server_log.go 头部说明）：
	// 句柄由服务进程自己持有，托盘自更新/退出（保留服务）都不会让它拿到 EPIPE 而静默退出。
	rotateServerLogIfLarge()
	logFile, lerr := openServerLogForChild()
	if lerr != nil {
		log.Printf("打开服务日志文件失败（服务输出将丢弃）: %v", lerr)
	} else {
		cmd.Stdout = logFile
		cmd.Stderr = logFile
	}
	cmd.Stdin = nil

	serverFrom := serverLogSizeOrZero() // spawn 前的服务日志长度：tail 从这里开始，避免重放历史
	from := logSizeOrZero()             // 本次启动前的日志长度（访问链接改从 server.log 捕获，见下）
	if err := cmd.Start(); err != nil {
		if logFile != nil {
			_ = logFile.Close()
		}
		log.Printf("failed to start server: %v", err)
		return false, nil
	}
	if logFile != nil {
		_ = logFile.Close() // 子进程已持有自己的副本；托盘关掉本地副本不影响它继续写
	}
	startServerLogTailAt(serverFrom) // 从 spawn 前偏移开始，只并本次新输出（行前缀 [server]）
	serverCmd = cmd
	serverStartGen.Add(1) // 新代次：仍在观察旧进程的启动校验据此让位
	gen := serverStartGen.Load()
	serverProcAlive.Store(true) // 看门狗据此区分「慢启动」与「静默死亡」（见 service_watchdog.go）
	serverStartedPort = port    // 记录实际启动端口（端口修改提示与状态展示依据）
	trackChildProcess(cmd.Process)
	exitCh := make(chan error, 1)
	go func() {
		err := cmd.Wait()
		if serverStartGen.Load() == gen {
			serverProcAlive.Store(false) // 本代次进程已退出：后续探测按「死亡」判定（新代次不会被误清）
		}
		stopServerLogTail() // 进程退出：停机前把残留半行补进统一日志
		exitCh <- err
		noteServerExit(gen, err) // 意外退出（含 DSH 自请求重启）交给守护快速拉起，见 service_supervisor.go
	}()
	log.Printf("server started, pid=%d", cmd.Process.Pid)
	go captureStartedTokenURL(from, serverFrom) // 捕获本次启动打印的访问链接（含新 token）缓存备后用
	return true, exitCh
}

func killServer() {
	serverStopByTray.Store(true) // 托盘主动停服：启动健康校验据此让位（见 serverStopByTray 说明）
	setServerTokenURL("")        // 服务已停：旧访问链接（旧 token）不再对应当前服务，清缓存
	clearPersistedTokenURL()     // 连同缓存文件一并清除（下次启动不应再沿用）
	// 终止本应用启动的服务器进程树
	if serverCmd != nil && serverCmd.Process != nil {
		log.Printf("killing server process tree pid=%d", serverCmd.Process.Pid)
		cmd := exec.Command("taskkill", "/PID", strconv.Itoa(serverCmd.Process.Pid), "/T", "/F")
		hideCmdWindow(cmd)
		_ = cmd.Run()
		serverCmd = nil
	}
	// 终止监听本端口的 dsh web 进程（即使不是本应用启动的）
	if pid, err := findListenerPID(port); err == nil {
		log.Printf("killing listener pid=%d on port %d", pid, port)
		cmd := exec.Command("taskkill", "/PID", strconv.Itoa(pid), "/T", "/F")
		hideCmdWindow(cmd)
		_ = cmd.Run()
	}
}

func findListenerPID(port int) (int, error) {
	cmd := exec.Command("netstat", "-ano", "-p", "TCP")
	hideCmdWindow(cmd)
	out, err := cmd.Output()
	if err != nil {
		return 0, err
	}
	suffix := ":" + strconv.Itoa(port)
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) >= 5 && f[0] == "TCP" && strings.HasSuffix(f[1], suffix) && f[3] == "LISTENING" {
			if pid, err := strconv.Atoi(f[4]); err == nil {
				return pid, nil
			}
		}
	}
	return 0, fmt.Errorf("no listener on port %d", port)
}

// killProcessTreePID 强制终止指定 PID 的整个进程树（taskkill /T /F）。
// 取消导入对齐时 pnpm 是 cmd 包装 + node 子进程——只杀直接子进程会遗留 node 并让
// 继承的管道句柄卡死 cmd.Wait()，必须整树终止。
func killProcessTreePID(pid int) {
	if pid <= 0 {
		return
	}
	log.Printf("killing process tree pid=%d", pid)
	cmd := exec.Command("taskkill", "/PID", strconv.Itoa(pid), "/T", "/F")
	hideCmdWindow(cmd)
	_ = cmd.Run()
}

func openBrowser(url string) {
	cmd := exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	if err := cmd.Start(); err != nil {
		log.Printf("open browser failed: %v", err)
		return
	}
	trackChildProcess(cmd.Process)
}

// openDir 用资源管理器打开目录。此前 exec.Command("explorer", dir) 在部分环境下无反应
// （explorer 命令行解析/已运行实例的参数行为差异），改用 ShellExecuteW("open", dir)，
// 由 shell32 直接打开目录，最可靠且自动前台。
func openDir(dir string) {
	modShell32 := syscall.NewLazyDLL("shell32.dll")
	pShellExecuteW := modShell32.NewProc("ShellExecuteW")
	op, _ := syscall.UTF16PtrFromString("open")
	d, _ := syscall.UTF16PtrFromString(dir)
	// ShellExecuteW 返回值 > 32 表示成功
	r, _, _ := pShellExecuteW.Call(0, uintptr(unsafe.Pointer(op)), uintptr(unsafe.Pointer(d)), 0, 0, 1 /* SW_SHOWNORMAL */)
	if uintptr(r) <= 32 {
		log.Printf("open dir failed via ShellExecuteW: %v", r)
	}
}

// revealFile 在资源管理器中打开文件所在目录并选中该文件（导出完成后便于核对落盘位置）。
// explorer.exe /select,<path> 不经 cmd shell 传参；失败时回退 openDir 打开所在目录。
func revealFile(path string) {
	sel := "/select," + path
	cmd := exec.Command("explorer", sel)
	if err := cmd.Start(); err != nil {
		log.Printf("reveal via explorer failed (%v), fallback openDir", err)
		openDir(filepath.Dir(path))
		return
	}
	trackChildProcess(cmd.Process)
}

// downloadsDir 通过 SHGetKnownFolderPath 获取 Windows 真实「下载」目录（FOLDERID_Downloads）。
// 相比硬编码 <home>\Downloads，可正确处理 OneDrive / 盘符重定向 / 本地化目录名等场景；
// 失败返回空串，由调用方回退。
func downloadsDir() string {
	const folderIDDownloads = "374DE290-123F-4565-9164-39C4925E467B"
	var guid syscall.GUID
	if _, err := fmt.Sscanf(folderIDDownloads, "%08x-%04x-%04x-%02x%02x-%02x%02x%02x%02x%02x%02x",
		&guid.Data1, &guid.Data2, &guid.Data3,
		&guid.Data4[0], &guid.Data4[1], &guid.Data4[2], &guid.Data4[3],
		&guid.Data4[4], &guid.Data4[5], &guid.Data4[6], &guid.Data4[7]); err != nil {
		return ""
	}
	modShell32 := syscall.NewLazyDLL("shell32.dll")
	pSHGetKnownFolderPath := modShell32.NewProc("SHGetKnownFolderPath")
	coTaskMemFree := syscall.NewLazyDLL("ole32.dll").NewProc("CoTaskMemFree")
	var path *uint16
	ret, _, _ := pSHGetKnownFolderPath.Call(
		uintptr(unsafe.Pointer(&guid)),
		0, // KF_FLAG_DEFAULT
		0, // hToken
		uintptr(unsafe.Pointer(&path)),
	)
	if ret != 0 || path == nil {
		return ""
	}
	defer coTaskMemFree.Call(uintptr(unsafe.Pointer(path)))
	return syscall.UTF16ToString((*[1 << 20]uint16)(unsafe.Pointer(path))[:])
}

func isAutostartEnabled() bool {
	cmd := exec.Command("reg", "query", registryPath, "/v", registryName)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	return cmd.Run() == nil
}

// writeLaunchAgentPlist Windows 对应实现：自愈刷新注册表自启动项（幂等补 --autostart）。
// 与 main() 中 macOS 的「自愈仅写文件不注销 job」语义一致：reg add /f 只覆盖条目，
// 不影响当前运行进程。
func writeLaunchAgentPlist() error { return enableAutostart() }

// startSignalHandling Windows：占位实现。托盘自带消息循环，关机/注销由系统消息
// （WM_QUERYENDSESSION 等）自理，无需 SIGTERM 信号处理。
func startSignalHandling() {}

func enableAutostart() error {
	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("cannot resolve exe path: %w", err)
	}
	val := `"` + exe + `" --autostart`
	cmd := exec.Command("reg", "add", registryPath, "/v", registryName, "/t", "REG_SZ", "/d", val, "/f")
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("reg add autostart failed: %v: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func disableAutostart() error {
	if !isAutostartEnabled() {
		return nil // 键不存在：无需删除
	}
	cmd := exec.Command("reg", "delete", registryPath, "/v", registryName, "/f")
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("reg delete autostart failed: %v: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func runHidden(name string, args ...string) {
	cmd := exec.Command(name, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	out, err := cmd.CombinedOutput()
	if err != nil {
		log.Printf("cmd %s %v failed: %v: %s", name, args, err, string(out))
	}
}

func runInstaller() {
	tmp := filepath.Join(os.TempDir(), "dsh-systray-install-prereqs.ps1")
	script := strings.ReplaceAll(string(installScript), "{{HARNESS_DIR}}", harnessDir)
	if err := os.WriteFile(tmp, []byte(script), 0o644); err != nil {
		log.Printf("write installer failed: %v", err)
		showMessageBox(T("检测到缺少运行依赖，但无法写入安装脚本。"), appName)
		return
	}

	ps := fmt.Sprintf(
		`Start-Process -Verb RunAs -Wait -FilePath 'powershell.exe' -ArgumentList '-NoProfile -ExecutionPolicy Bypass -File "%s"'`,
		tmp,
	)
	cmd := exec.Command("powershell", "-NoProfile", "-ExecutionPolicy", "Bypass", "-Command", ps)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	if err := cmd.Run(); err != nil {
		log.Printf("installer failed: %v", err)
	}

	// 结果由 main() 重新检查 prereqsOK 后统一处理
	if prereqsOK() {
		log.Printf("prerequisites now satisfied")
	} else {
		log.Printf("prerequisites still missing after installer")
	}
}

func acquireSingleInstance() (func(), bool) {
	kernel32 := syscall.NewLazyDLL("kernel32.dll")
	createMutex := kernel32.NewProc("CreateMutexW")
	closeHandle := kernel32.NewProc("CloseHandle")

	name, err := syscall.UTF16PtrFromString(mutexName)
	if err != nil {
		return func() {}, true
	}
	h, _, callErr := createMutex.Call(0, 0, uintptr(unsafe.Pointer(name)))
	if h == 0 {
		return func() {}, true
	}
	// 用 Call 返回的 err（GetLastError 的即时值）判断互斥体是否已存在。
	// 不要单独再调 GetLastError：期间运行时可能重置 last-error，导致误判。
	if callErr == syscall.ERROR_ALREADY_EXISTS {
		// 更新后重启：旧实例正在退出，允许新实例接管（否则会被误判为重复运行而退场）。
		if os.Getenv(postUpdateEnv) == "1" {
			return func() { closeHandle.Call(h) }, true
		}
		closeHandle.Call(h)
		return func() {}, false
	}
	return func() { closeHandle.Call(h) }, true
}

func messageBoxResult(text, caption string, flags uintptr) uintptr {
	user32 := syscall.NewLazyDLL("user32.dll")
	msgBox := user32.NewProc("MessageBoxW")
	t, _ := syscall.UTF16PtrFromString(text)
	c, _ := syscall.UTF16PtrFromString(caption)
	ret, _, _ := msgBox.Call(0, uintptr(unsafe.Pointer(t)), uintptr(unsafe.Pointer(c)), flags)
	return ret
}

func showMessageBox(text, caption string) {
	runModernDialog(caption, text, []string{"确定"}, 0)
}

// askGitHubAuth 私有仓库插件的 GitHub 授权确认：true=用户点「登录 GitHub」。
// 文案由调用方（gh.go）给出；按钮顺序与其它询问弹窗一致（主操作在右）。
func askGitHubAuth(msg string) bool {
	return runModernDialog(appName, msg, []string{T("取消"), T(ghLoginLabel)}, 1) == 1
}

// askStopServer 退出前询问是否停止后台 Web 服务：0=停止并退出，1=保留服务，-1=取消退出。
func askStopServer() int {
	return runModernDialog(appName, T("是否停止后台 Web 服务？\n\n「确定」将停止服务并退出；\n「保留后台服务」仅关闭托盘，服务继续运行。"), []string{T("确定"), T("保留后台服务")}, 0)
}

func showReadyPrompt(url string) {
	// 截图/演示模式（shotMode 或 SHOW_WINDOW=1）抑制就绪弹窗：置顶模态会阻塞截图脚本的
	// PrintWindow/前台切换（此前的 EN/中文截图均可能被它挡住而超时跳过）。
	if shotMode || os.Getenv("DSH_SYSTRAY_SHOW_WINDOW") == "1" {
		return
	}
	// 询问文案随启动方式切换：desktop 下「打开」指向官方桌面端（见 desktop_app.go）。
	msg := T("DeepSeek Harness 服务已就绪。\n是否立即打开 Web UI？")
	if launchTargetIsDesktop() {
		msg = T("DeepSeek Harness 服务已就绪。\n是否立即打开 Desktop UI？")
	}
	ret := runModernDialog(appName, msg, []string{T("打开"), T("取消")}, 0)
	if ret == 0 {
		openDefaultUI()
	}
}

// askUpdateDialog 提示用户发现新版本：true=立即更新。
func askUpdateDialog(newVer string) bool {
	msg := TF("发现新版本 %s（当前版本 %s）。\n是否立即下载并更新？", withV(newVer), withV(appVersion))
	return runModernDialog(appName, msg, []string{T("立即更新"), T("稍后")}, 0) == 0
}

// askUpdateHarness 提示用户 DeepSeek Harness 有新版本：true=先更新 Harness。
func askUpdateHarness(newVer, curVer string) bool {
	msg := TF("DeepSeek Harness 有新版本 %s（当前 %s）。\n是否先更新 Harness？", withV(newVer), withV(curVer))
	return runModernDialog(appName, msg, []string{T("更新 Harness"), T("稍后")}, 0) == 0
}

// askApplyPendingChanges 关闭/隐藏设置窗口前询问是否立即应用待应用变更（Harness 更新/插件变更）：
// true=立即应用。harnessKind：""=无，web=Harness 更新，desktop=桌面端更新。
func askApplyPendingChanges(n int, harnessKind string) bool {
	if harnessKind == "desktop" {
		msg := TF("有 %d 项变更尚未应用（含桌面端更新）。\n是否现在应用？", n)
		return runModernDialog(appName, msg, []string{T("立即应用"), T("稍后")}, 0) == 0
	}
	if harnessKind != "" {
		msg := TF("有 %d 项变更尚未应用（含 Harness 更新）。\n是否现在应用？", n)
		return runModernDialog(appName, msg, []string{T("立即应用"), T("稍后")}, 0) == 0
	}
	msg := TF("有 %d 项插件变更尚未应用。\n是否现在应用并重启服务？", n)
	return runModernDialog(appName, msg, []string{T("立即应用并重启"), T("稍后")}, 0) == 0
}

// askMoveOverwriteLocal 文件同步「移动」时目标已有同名且内容不同的文件：true=覆盖。
// 覆盖后目标原内容不再保留副本，因此默认按钮放在「取消」上（误点不会丢数据）。
func askMoveOverwriteLocal(n int) bool {
	if shotMode {
		return true // 截图/演示模式不弹窗
	}
	msg := TF("目标位置已有 %d 个同名文件，内容与本机不同。\n覆盖后这些文件将被替换，不再保留副本。\n\n是否继续移动？", n)
	return runModernDialog(appName, msg, []string{T("取消"), T("覆盖")}, 0) == 1
}

// replaceAndRelaunch 替换当前 exe 并重启。Windows 不允许覆盖正在运行的 exe，
// 采用「改名旧程序 → 换入新程序 → 重启」方案（minio/selfupdate 同款思路）。
// 新 exe 可能位于其他盘符（临时目录在 C:、程序在 D:），os.Rename 无法跨盘移动，
// 因此先把新 exe 复制到自身目录的同盘临时文件（.new），再做同盘改名换入。
func replaceAndRelaunch(newExe string) error {
	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("无法定位当前程序路径：%w", err)
	}

	// 复制到自身目录（与 exe 同盘）的临时文件，规避跨盘 rename 失败
	tmpTarget := exe + ".new"
	if err := copyFile(newExe, tmpTarget); err != nil {
		return fmt.Errorf("无法写入新程序：%w", err)
	}
	defer os.Remove(tmpTarget)

	oldPath := exe + ".old"
	_ = os.Remove(oldPath)
	if err := os.Rename(exe, oldPath); err != nil {
		_ = os.Remove(tmpTarget)
		return fmt.Errorf("无法重命名当前程序（所在目录可能无写权限）：%w", err)
	}
	if err := os.Rename(tmpTarget, exe); err != nil {
		_ = os.Rename(oldPath, exe) // 回滚，恢复旧程序
		return fmt.Errorf("无法写入新程序：%w", err)
	}
	if singleInstanceRelease != nil {
		singleInstanceRelease() // 释放单实例互斥体，便于新进程立即接管
	}
	cmd := exec.Command(exe)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	cmd.Env = append(os.Environ(), postUpdateEnv+"=1") // 标记为更新后重启，允许接管单实例
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("更新完成但重启失败：%w", err)
	}
	log.Printf("update applied, relaunching %s", exe)
	os.Exit(0)
	return nil
}

// copyFile 复制源文件到目标；目标先写临时再改名（避免复制中途损坏）。
func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp := dst + ".tmp"
	out, err := os.Create(tmp)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		os.Remove(tmp)
		return err
	}
	if err := out.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, dst)
}

// startUpdateApply Windows：进程内执行更新——进度窗口下载 → 校验 → 解压 → 替换 → 自动重启。
// 进度窗口关闭时提示是否取消；确认取消则终止下载/更新（可取消 context）。
func startUpdateApply(rel *latestRelease) {
	assetName := updateAssetName()
	var zipURL, sumURL string
	for _, a := range rel.Assets {
		switch a.Name {
		case assetName:
			zipURL = a.BrowserDownloadURL
		case "SHA256SUMS.txt":
			sumURL = a.BrowserDownloadURL
		}
	}
	if zipURL == "" {
		showMessageBox(T("未找到适用于当前系统的更新包。"), appName)
		return
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	registerActiveUpdate(cancel)
	defer clearActiveUpdate()

	splash := startSplash(T("正在准备更新…"))
	splash.SetOnClose(func() bool {
		if askCancelUpdate() {
			log.Printf("update cancelled by user")
			cancel()
			return true // 关闭进度窗口并中止
		}
		return false // 继续更新，不关闭窗口
	})

	dir, err := os.MkdirTemp("", "dsh-systray-update-*")
	if err != nil {
		splash.Close()
		showMessageBox("创建临时目录失败：\n"+err.Error(), appName)
		emitUpdateDone(false, false, err.Error())
		return
	}
	defer os.RemoveAll(dir)

	zipPath := filepath.Join(dir, assetName)
	splash.Update(TF("正在下载 %s…", assetName), 0.08)
	if err := downloadFileWithProgress(ctx, zipURL, zipPath, func(pct float64) {
		splash.Update(fmt.Sprintf("正在下载 %s（%.0f%%）…", assetName, pct*100), 0.08+0.52*pct)
	}); err != nil {
		splash.Close()
		if ctx.Err() != nil {
			emitUpdateDone(false, true, "") // 用户取消，不做错误提示
			return
		}
		showMessageBox("下载更新包失败：\n"+err.Error()+"\n\n请检查网络，或稍后重试。", appName)
		emitUpdateDone(false, false, err.Error())
		return
	}

	if sumURL != "" {
		sumPath := filepath.Join(dir, "SHA256SUMS.txt")
		if err := downloadFileTo(ctx, sumURL, sumPath); err != nil && ctx.Err() != nil {
			splash.Close()
			emitUpdateDone(false, true, "") // 用户取消
			return
		} else if err == nil {
			if err := verifyChecksum(zipPath, assetName, sumPath); err != nil {
				splash.Close()
				showMessageBox("更新包校验失败：\n"+err.Error(), appName)
				emitUpdateDone(false, false, err.Error())
				return
			}
		} else {
			log.Printf("checksum file unavailable: %v", err)
		}
	}

	if ctx.Err() != nil {
		splash.Close()
		emitUpdateDone(false, true, "")
		return
	}
	splash.Update(T("正在解压安装…"), 0.65)
	extractDir := filepath.Join(dir, "extract")
	if err := os.MkdirAll(extractDir, 0o755); err != nil {
		splash.Close()
		showMessageBox("解压失败：\n"+err.Error(), appName)
		emitUpdateDone(false, false, err.Error())
		return
	}
	if err := extractUpdateZip(zipPath, extractDir); err != nil {
		splash.Close()
		showMessageBox("解压更新包失败：\n"+err.Error(), appName)
		emitUpdateDone(false, false, err.Error())
		return
	}
	payload, err := updatePayloadPath(extractDir)
	if err != nil {
		splash.Close()
		showMessageBox("更新包内容异常：\n"+err.Error(), appName)
		emitUpdateDone(false, false, err.Error())
		return
	}
	if ctx.Err() != nil {
		splash.Close()
		emitUpdateDone(false, true, "")
		return
	}
	setUpdateFinalizing() // 进入替换阶段：不再接受取消
	splash.Update(T("正在更新程序…"), 0.9)
	if err := replaceAndRelaunch(payload); err != nil {
		splash.Close()
		showMessageBox("重启失败：\n"+err.Error()+"\n\n程序已替换，请手动重启。", appName)
		emitUpdateDone(false, false, err.Error())
		return
	}
	// replaceAndRelaunch 成功后内部 os.Exit，不会走到这里
}

// askCancelUpdate 关闭下载进度窗口时询问是否取消更新：true=确认取消。
func askCancelUpdate() bool {
	return runModernDialog(appName, T("是否取消更新？"), []string{T("取消更新"), T("继续更新")}, 0) == 0
}

// setClipboardText 把 UTF-16 文本写入系统剪贴板（CF_UNICODETEXT，路径含中文时无编码问题）。
// OpenClipboard 可能因其他进程瞬时占用而失败：短重试后返回错误（调用方给用户可理解提示）。
// SetClipboardData 成功后内存所有权归系统，不得 GlobalFree。
func setClipboardText(text string) error {
	user32 := syscall.NewLazyDLL("user32.dll")
	kernel32 := syscall.NewLazyDLL("kernel32.dll")
	openClipboard := user32.NewProc("OpenClipboard")
	emptyClipboard := user32.NewProc("EmptyClipboard")
	setClipboardData := user32.NewProc("SetClipboardData")
	closeClipboard := user32.NewProc("CloseClipboard")
	globalAlloc := kernel32.NewProc("GlobalAlloc")
	globalLock := kernel32.NewProc("GlobalLock")
	globalUnlock := kernel32.NewProc("GlobalUnlock")
	// kernel32 只导出 RtlMoveMemory（CopyMemory 是 C 头文件宏、非 DLL 导出符号；
	// 此前 NewProc("CopyMemory") 在调用时 mustFind panic，日志路径复制从未成功过）
	copyMemory := kernel32.NewProc("RtlMoveMemory")

	var opened uintptr
	for i := 0; i < 10; i++ {
		r, _, _ := openClipboard.Call(0) // hwnd=0：剪贴板与当前任务关联，不依赖主窗口
		if r != 0 {
			opened = r
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if opened == 0 {
		return errors.New("无法打开系统剪贴板（可能被其他程序占用），请重试")
	}
	defer closeClipboard.Call()

	if r, _, _ := emptyClipboard.Call(); r == 0 {
		return errors.New("无法清空系统剪贴板")
	}
	// 组 UTF-16LE 字节（UTF16FromString 返回含结尾 NUL 的序列；Windows 小端）。
	// 锁定地址以 uintptr 原样传给 CopyMemory，源为 Go []byte（Pointer→uintptr，
	// 项目既有惯例）；不做 uintptr→unsafe.Pointer 直转（go vet unsafeptr 会告警）。
	u16, _ := syscall.UTF16FromString(text)
	raw := make([]byte, 0, len(u16)*2)
	for _, c := range u16 {
		raw = append(raw, byte(c), byte(c>>8))
	}
	const gmemMoveable = 0x0002
	hMem, _, _ := globalAlloc.Call(gmemMoveable, uintptr(len(raw)))
	if hMem == 0 {
		return errors.New("剪贴板内存分配失败")
	}
	addr, _, _ := globalLock.Call(hMem)
	if addr == 0 {
		return errors.New("剪贴板内存锁定失败")
	}
	copyMemory.Call(addr, uintptr(unsafe.Pointer(&raw[0])), uintptr(len(raw)))
	globalUnlock.Call(hMem)
	if r, _, _ := setClipboardData.Call(13 /* CF_UNICODETEXT */, hMem); r == 0 {
		return errors.New("写入系统剪贴板失败")
	}
	return nil
}

// ==================== 官方桌面端（Windows） ====================

// desktopUninstallKeyPaths Windows 卸载登记位置（安装器按当前用户安装写 HKCU；
// 机器级安装写 HKLM，另有 32 位视图兼容项）。
var desktopUninstallKeyPaths = []string{
	`Software\Microsoft\Windows\CurrentVersion\Uninstall`,
	`Software\WOW6432Node\Microsoft\Windows\CurrentVersion\Uninstall`,
}

// detectDesktopApp 识别官方桌面端是否安装：优先读卸载登记（安装器写入 DisplayName /
// DisplayVersion / InstallLocation / DisplayIcon），登记项存在但程序已被删除时视为未安装，
// 避免托盘「打开」指向空路径；注册表整体缺失（异常卸载残留 / 绿色部署）时按常见安装目录兜底。
func detectDesktopApp() desktopAppInfo {
	for _, root := range []registry.Key{registry.CURRENT_USER, registry.LOCAL_MACHINE} {
		for _, base := range desktopUninstallKeyPaths {
			if info, ok := desktopAppFromUninstallRoot(root, base); ok {
				return info
			}
		}
	}
	for _, dir := range desktopCandidateDirs() {
		exe := filepath.Join(dir, desktopExeName)
		if fileExists(exe) {
			return desktopAppInfo{
				Installed:    true,
				Exe:          exe,
				DisplayPath:  filepath.Dir(exe),
				ResourcesDir: filepath.Join(filepath.Dir(exe), "resources"),
			}
		}
	}
	return desktopAppInfo{}
}

// desktopAppFromUninstallRoot 在给定卸载登记根下找官方桌面端条目。
func desktopAppFromUninstallRoot(root registry.Key, base string) (desktopAppInfo, bool) {
	k, err := registry.OpenKey(root, base, registry.READ)
	if err != nil {
		return desktopAppInfo{}, false
	}
	defer k.Close()
	names, err := k.ReadSubKeyNames(-1)
	if err != nil {
		return desktopAppInfo{}, false
	}
	for _, name := range names {
		sub, err := registry.OpenKey(root, base+`\`+name, registry.READ)
		if err != nil {
			continue
		}
		display, _, _ := sub.GetStringValue("DisplayName")
		if !isDesktopDisplayName(display) {
			sub.Close()
			continue
		}
		ver, _, _ := sub.GetStringValue("DisplayVersion")
		loc, _, _ := sub.GetStringValue("InstallLocation")
		icon, _, _ := sub.GetStringValue("DisplayIcon")
		sub.Close()
		if ver == "" {
			ver = versionFromDesktopDisplayName(display)
		}
		exe := desktopExeFromIcon(icon)
		if exe == "" && strings.TrimSpace(loc) != "" {
			exe = filepath.Join(strings.TrimSpace(loc), desktopExeName)
		}
		if exe == "" || !fileExists(exe) {
			continue
		}
		dir := filepath.Dir(exe)
		return desktopAppInfo{
			Installed:    true,
			Version:      ver,
			Exe:          exe,
			DisplayPath:  dir,
			ResourcesDir: filepath.Join(dir, "resources"),
		}, true
	}
	return desktopAppInfo{}, false
}

// desktopExeFromIcon 见 desktop_app.go（纯解析，放在公共文件里以便跨平台单测）。

// desktopCandidateDirs 注册表缺失时的兜底安装目录（官方安装器的默认位置；安装器允许
// 自定义目录，那种情况只有注册表能找到）。
func desktopCandidateDirs() []string {
	var out []string
	add := func(base, sub string) {
		if strings.TrimSpace(base) != "" {
			out = append(out, filepath.Join(base, sub))
		}
	}
	if la := os.Getenv("LOCALAPPDATA"); la != "" {
		add(filepath.Join(la, "Programs"), "deepseek-harness")
	}
	add(os.Getenv("ProgramFiles"), "deepseek-harness")
	add(os.Getenv("ProgramFiles(x86)"), "deepseek-harness")
	return out
}

// desktopProcessIDs 按可执行文件名收集官方桌面端进程（Electron 的主进程与渲染/GPU 子进程同名，
// 一并返回：结束它们才能让应用真正退出）。
func desktopProcessIDs(info desktopAppInfo) []uint32 {
	want := desktopExeBaseName(info)
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return nil
	}
	defer windows.CloseHandle(snap)
	var pids []uint32
	var entry windows.ProcessEntry32
	entry.Size = uint32(unsafe.Sizeof(entry))
	for err := windows.Process32First(snap, &entry); err == nil; err = windows.Process32Next(snap, &entry) {
		if strings.EqualFold(windows.UTF16ToString(entry.ExeFile[:]), want) {
			pids = append(pids, entry.ProcessID)
		}
	}
	return pids
}

// desktopAppProcessRunning 官方桌面端主进程是否在运行：遍历进程快照按可执行文件名匹配
// （比 tasklist 子进程更快，也不受控制台窗口影响；Electron 会派生多个同名子进程，
// 命中任意一个即视为在运行）。
func desktopAppProcessRunning(info desktopAppInfo) bool {
	return len(desktopProcessIDs(info)) > 0
}

// killDesktopAppProcesses 结束官方桌面端进程（重置前主动退出：清数据不被文件占用、
// 安装程序也要求桌面端已退出）。Windows 无「礼貌退出」通道（Electron 收到关闭窗口通常只是
// 收进托盘），按进程名逐个 TerminateProcess；同名子进程一并结束。
func killDesktopAppProcesses(info desktopAppInfo) error {
	pids := desktopProcessIDs(info)
	if len(pids) == 0 {
		return nil
	}
	var firstErr error
	killed := 0
	for _, pid := range pids {
		h, oerr := windows.OpenProcess(windows.PROCESS_TERMINATE, false, pid)
		if oerr != nil {
			if firstErr == nil {
				firstErr = oerr
			}
			continue
		}
		terr := windows.TerminateProcess(h, 1)
		windows.CloseHandle(h)
		if terr != nil {
			if firstErr == nil {
				firstErr = terr
			}
			continue
		}
		killed++
	}
	log.Printf("desktop reset: terminated %d/%d process(es) of %s", killed, len(pids), desktopExeBaseName(info))
	return firstErr
}

// runDesktopInstallerSilent 覆盖安装到指定目录：参数与桌面端**自带的更新器**
// （electron-updater 的 NsisUpdater）一致，见 desktopSilentInstallArgs：
// `installer.exe --updated /S /D=<安装目录>` —— 装过的设备重置时直接用所选版本覆盖原路径。
//
// 非 0 退出**不直接判失败**（部分情形如「已是最新」也会返回非 0），真正判据是安装后的版本验收
// （runDesktopResetFlow 调 waitDesktopInstalledVersion）；这里只记日志便于排障。
// 安装器卡住（超时）才按失败处理并结束它，避免留下半装状态由用户面对。
func runDesktopInstallerSilent(installer, dir string, timeout time.Duration) error {
	p := strings.TrimSpace(installer)
	if p == "" || !fileExists(p) {
		return errors.New("安装包不存在")
	}
	if strings.TrimSpace(dir) == "" {
		return errors.New("未确定原安装路径")
	}
	cmd := exec.Command(p, desktopSilentInstallArgs(dir)...)
	cmd.Dir = filepath.Dir(p)
	if err := cmd.Start(); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			log.Printf("desktop reset: installer exited with %v (按版本验收判定是否生效)", err)
		}
		return nil
	case <-time.After(timeout):
		_ = cmd.Process.Kill()
		return fmt.Errorf("安装程序超过 %s 未结束", timeout)
	}
}

// launchDesktopApp 启动官方桌面端：未运行则拉起；已运行则重复启动即可把既有窗口唤到前台
// （桌面端为单实例应用，第二个实例会触发 second-instance → 显示窗口后自行退出）。
//
// 不登记为派生子进程：托盘退出时不应连带结束桌面端（用户的任务要继续跑）。
func launchDesktopApp(info desktopAppInfo) error {
	exe := strings.TrimSpace(info.Exe)
	if exe == "" || !fileExists(exe) {
		return errors.New("未找到桌面端可执行文件")
	}
	cmd := exec.Command(exe)
	cmd.Dir = filepath.Dir(exe)
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() { _ = cmd.Wait() }() // 桌面端长期运行：异步回收，不阻塞调用方
	return nil
}

// launchInstallerFile 用系统默认方式打开安装包（Windows 下即运行 NSIS 安装程序）。
func launchInstallerFile(path string) error {
	p := strings.TrimSpace(path)
	if p == "" || !fileExists(p) {
		return errors.New("安装包不存在")
	}
	modShell32 := syscall.NewLazyDLL("shell32.dll")
	pShellExecuteW := modShell32.NewProc("ShellExecuteW")
	op, _ := syscall.UTF16PtrFromString("open")
	f, _ := syscall.UTF16PtrFromString(p)
	// ShellExecuteW 返回值 > 32 表示成功
	r, _, callErr := pShellExecuteW.Call(0, uintptr(unsafe.Pointer(op)), uintptr(unsafe.Pointer(f)), 0, 0, 1 /* SW_SHOWNORMAL */)
	if r <= 32 {
		if callErr != nil && callErr.Error() != "The operation completed successfully." {
			return fmt.Errorf("ShellExecuteW 失败：%w", callErr)
		}
		return fmt.Errorf("ShellExecuteW 返回码 %d", r)
	}
	return nil
}

// openFile 以系统默认方式打开文件（文件同步列表的「打开」）。
func openFile(path string) error {
	return shellExecutePath("open", path)
}

// openFileWith 让用户重新选择打开方式（「打开方式」对话框）。
func openFileWith(path string) error {
	return shellExecutePath("openas", path)
}

// shellExecutePath 调 ShellExecuteW 执行给定谓词；用户取消对话框返回 errOpenCanceled（不算失败）。
func shellExecutePath(verb, path string) error {
	p := strings.TrimSpace(path)
	if p == "" || !fileExists(p) {
		return errors.New("文件不存在")
	}
	modShell32 := syscall.NewLazyDLL("shell32.dll")
	pShellExecuteW := modShell32.NewProc("ShellExecuteW")
	op, _ := syscall.UTF16PtrFromString(verb)
	f, _ := syscall.UTF16PtrFromString(p)
	// owner 必须是主窗口：「打开方式」是模态对话框，无 owner 时它会落在后台、用户看不到；
	// 弹前先把主窗口带到前台（docs/DESIGN.md 第 6 节）。默认打开则由目标应用自己接管前台。
	hwnd := wailsMainHWND()
	if verb == "openas" {
		forceForeground(hwnd)
	}
	// ShellExecuteW 返回值 > 32 表示成功
	r, _, callErr := pShellExecuteW.Call(hwnd, uintptr(unsafe.Pointer(op)), uintptr(unsafe.Pointer(f)), 0, 0, 1 /* SW_SHOWNORMAL */)
	if r > 32 {
		return nil
	}
	return shellExecuteFailure(r, callErr)
}

// shellExecuteFailure 把 ShellExecuteW 的失败转成用户能照着做的提示。
// r 是 ShellExecute 的返回码（≤32 才有效），callErr 是 GetLastError。
func shellExecuteFailure(r uintptr, callErr error) error {
	// ERROR_CANCELLED(1223)：用户在「打开方式」对话框点了取消 —— 不是失败，界面上不该报错
	if errors.Is(callErr, syscall.Errno(1223)) {
		return errOpenCanceled
	}
	// SE_ERR_NOASSOC(31) / SE_ERR_ASSOCINCOMPLETE(27)：本机没有能打开该类型的应用，
	// 与 macOS 的 kLSApplicationNotFoundErr 是同一情形，给同一句可操作提示
	// （界面据此弹层引导选择打开方式，不再把返回码直接丢给用户）。
	if r == 31 || r == 27 {
		return errors.New(T("本机没有可打开该文件的应用，请选择打开方式"))
	}
	if callErr != nil && callErr.Error() != "The operation completed successfully." {
		return fmt.Errorf("ShellExecuteW 失败：%w", callErr)
	}
	return fmt.Errorf("ShellExecuteW 返回码 %d", r)
}

// askLaunchDesktopInstaller 桌面端正在运行时的确认：安装程序会要求先退出桌面端。
// 本程序不代为强制结束（可能中断用户正在跑的任务），只把后果说清楚再交给用户决定。
func askLaunchDesktopInstaller(running bool) bool {
	if !running {
		return true
	}
	msg := T("官方桌面端正在运行。\n\n安装程序会要求先退出桌面端（托盘图标右键 → 退出），否则无法完成安装。\n是否现在启动安装程序？")
	return runModernDialog(appName, msg, []string{T("启动安装程序"), T("稍后")}, 0) == 0
}

// askUnofficialDesktop 第三方构建通道仅 macOS Intel 启用，Windows 直接视为取消（不应被调用）。
func askUnofficialDesktop(officialVersion, unofficialVersion string) int {
	return unofficialDialogCancel
}

// askStartService 官方桌面端不可用、启动方式回退 Web UI 时的询问：是否现在启动后台服务。
// 不静默拉起：desktop 形态下用户并没有在用网页端，服务要不要起由用户决定。
func askStartService() bool {
	msg := T("官方桌面端已不可用，启动方式已回退为 Web UI。\n\n是否现在启动后台服务？")
	return runModernDialog(appName, msg, []string{T("启动服务"), T("暂不启动")}, 0) == 0
}

// askStopServiceForDrift 装上官方桌面端、启动方式切到 Desktop UI 时的询问：是否停掉后台 Web 服务。
// 与 askStartService 对称：桌面端自带引擎，端口上的服务只白占资源，但不静默杀掉用户可能正在用的会话。
func askStopServiceForDrift() bool {
	msg := T("已检测到官方桌面端，启动方式已切换为 Desktop UI。\n\n是否停止后台 Web 服务？（桌面端自带引擎，继续运行只会占用端口）")
	return runModernDialog(appName, msg, []string{T("停止服务"), T("保留服务")}, 0) == 0
}

// askLaunchTargetDesktopMissing 配置为 Desktop UI 但未检测到官方桌面端时的询问。
// 返回 "install"（安装桌面端）/ "web"（改用 Web UI）/ "keep"（保持现状）。
func askLaunchTargetDesktopMissing() string {
	msg := T("启动方式设置为 Desktop UI，但本机未检测到官方桌面端。\n\n可以现在安装官方桌面端，或改用托盘自带的 Web UI。")
	switch runModernDialog(appName, msg, []string{T("安装桌面端"), T("改用 Web UI"), T("保持现状")}, 1) {
	case 0:
		return "install"
	case 1:
		return "web"
	default:
		return "keep"
	}
}

// askLaunchTargetDesktopInstalled 配置为 Web UI 但检测到已安装官方桌面端时的询问。
// 返回 "desktop"（改用 Desktop UI）/ "keep"（保持现状）。
func askLaunchTargetDesktopInstalled() string {
	msg := T("启动方式设置为 Web UI，但本机已安装官方桌面端。\n\n是否改用 Desktop UI（官方桌面端）？")
	if runModernDialog(appName, msg, []string{T("改用 Desktop UI"), T("保持现状")}, 1) == 0 {
		return "desktop"
	}
	return "keep"
}

// askPortBlocked 后台服务端口不可用（被系统保留 / 被其它程序占用）时的询问。
// msg 由调用方（main.go 的 promptPortChange）拼好——文案与按钮都带端口号。
// 返回 "switch"（改用推荐端口并继续本次启动）/ "retry"（用户已自行处理，重新探测）/
// "logs"（打开日志目录）/ "keep"（暂不启动，含直接关掉弹窗）。
func askPortBlocked(suggest int, msg string) string {
	switch runModernDialog(appName, msg,
		[]string{TF("改用端口 %d", suggest), T("重试"), T("打开日志")}, 0) {
	case 0:
		return "switch"
	case 1:
		return "retry"
	case 2:
		return "logs"
	default:
		return "keep"
	}
}

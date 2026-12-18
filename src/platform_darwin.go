//go:build darwin

package main

import (
	"bytes"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"dsh-systray/internal/systray"
	wruntime "github.com/wailsapp/wails/v2/pkg/runtime"
)

//go:embed bootstrap/install-prereqs.sh
var installScript []byte

const launchAgentLabel = "com.deepseek.dsh-systray"

var serverCmd *exec.Cmd

// detectSystemLang 系统 UI 语言检测（macOS）：读 AppleLanguages 首选语言列表，
// 首项以 zh 开头判中文；异常时回退 LANG 环境变量；其余一律 en（仅区分 zh / en）。
func detectSystemLang() string {
	if out, err := exec.Command("defaults", "read", "-g", "AppleLanguages").Output(); err == nil {
		s := string(out)
		if i := strings.Index(s, "\""); i >= 0 {
			if j := strings.Index(s[i+1:], "\""); j >= 0 {
				code := strings.ToLower(s[i+1 : i+1+j])
				if strings.HasPrefix(code, "zh") {
					return "zh"
				}
				return "en"
			}
		}
	}
	if strings.HasPrefix(strings.ToLower(os.Getenv("LANG")), "zh") {
		return "zh"
	}
	return "en"
}

// ensureMainWindowForeground macOS：把应用激活到前台（macOS 无 Windows 式强制置顶，
// Wails 的 WindowShow 已触发应用激活；此处兜底按 bundle id 再激活一次）。
// 开发构建（裸二进制、非 .app 内运行）定位不到 bundle 时静默忽略。
func ensureMainWindowForeground() {
	_ = exec.Command("osascript", "-e", `tell application id "`+launchAgentLabel+`" to activate`).Run()
}

// candidateHarnessDirs 探测候选：用户主目录 + 默认目录。
func candidateHarnessDirs() []string {
	var out []string
	if home, err := os.UserHomeDir(); err == nil {
		out = append(out, filepath.Join(home, "deepseek-harness"))
	}
	out = append(out, defaultHarnessDir())
	return out
}

func defaultHarnessDir() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, "deepseek-harness")
}

// pickHarnessDir 弹出目录选择对话框（macOS choose folder），返回用户选择的目录；取消返回 ""。
func pickHarnessDir(title, initial string) string {
	script := fmt.Sprintf(`POSIX path of (choose folder with prompt "%s")`, escapeAppleScript(title))
	out, err := runAppleScript(script)
	if err != nil {
		return ""
	}
	p := strings.TrimSpace(string(out))
	return strings.TrimSuffix(p, "/")
}

// ---- 运行环境（macOS）：优先便携 Node/pnpm，缺省时才回退系统 PATH ----
// 与 Windows 便携运行时同一策略：应用自下载 node + 安装 pnpm 到用户目录，
// 不依赖 Homebrew/系统安装（原 brew 方案在无 brew 或网络受限时启动即失败）。

const (
	macNodeVersion = "v24.9.0" // 与 Windows 便携运行时保持一致
	macPnpmVersion = "10.34.5"
)

// runtimeDir 便携运行时根目录（macOS: ~/Library/Application Support/dsh-systray/runtime）。
func runtimeDir() string {
	base, err := os.UserConfigDir()
	if err != nil {
		base = os.TempDir()
	}
	return filepath.Join(base, "dsh-systray", "runtime")
}

func nodeDir() string { return filepath.Join(runtimeDir(), "node") }
func nodeBin() string { return filepath.Join(nodeDir(), "bin", "node") }

// pnpmWrapper 便携 pnpm 包装脚本（绝对路径调用便携 node 执行 pnpm.cjs，规避 PATH/env 依赖）。
func pnpmWrapper() string { return filepath.Join(runtimeDir(), "pnpm") }

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func nodeAvailable() bool {
	if fileExists(nodeBin()) {
		return true
	}
	_, err := exec.LookPath("node")
	return err == nil
}

func pnpmAvailable() bool {
	if fileExists(pnpmWrapper()) {
		return true
	}
	_, err := exec.LookPath("pnpm")
	return err == nil
}

// nodeCmd / pnpmCmd 优先返回便携运行时路径，其次系统 PATH。
func nodeCmd() string {
	if fileExists(nodeBin()) {
		return nodeBin()
	}
	return "node"
}

func pnpmCmd() string {
	if fileExists(pnpmWrapper()) {
		return pnpmWrapper()
	}
	return "pnpm"
}

func runtimeOK() bool { return nodeAvailable() && pnpmAvailable() }

// macNodeURLs 便携 Node 下载地址（多镜像，见 mirrors.go；DSH_NODE_MIRROR 可固定单一来源）。
func macNodeURLs() []string {
	file := fmt.Sprintf("%s/node-%s-darwin-%s.tar.gz", macNodeVersion, macNodeVersion, macArch())
	out := make([]string, 0, len(nodeDistBases()))
	for _, b := range nodeDistBases() {
		out = append(out, b+"/"+file)
	}
	return out
}

// ensureRuntime 下载便携 Node.js + 安装 pnpm（无 brew / 无需管理员，多镜像自动切换）。
// 失败返回错误，错误信息含失败来源与可用环境变量（DSH_NODE_MIRROR / DSH_NPM_REGISTRY）。
func ensureRuntime(splash *SplashState) error {
	refreshEnvPath()
	if runtimeOK() {
		return nil
	}
	if err := os.MkdirAll(runtimeDir(), 0o755); err != nil {
		return err
	}
	if !nodeAvailable() {
		tgz := filepath.Join(runtimeDir(), "node.tgz")
		urls := macNodeURLs()
		err := mirrorDownload(urls, tgz, "Node.js", 4*time.Minute, func(host string, pct float64) {
			splash.Update(fmt.Sprintf("正在下载 Node.js 运行时（来源：%s，%.0f%%）…", host, pct*100), 0.10)
		})
		if err != nil {
			return err
		}
		splash.Update(T("正在解压 Node.js 运行时…"), 0.24)
		if err := os.MkdirAll(runtimeDir(), 0o755); err != nil {
			return err
		}
		if err := runTarXzf(tgz, runtimeDir()); err != nil {
			return fmt.Errorf("解压 Node.js 失败：%w", err)
		}
		_ = os.Remove(tgz)
		// 归档内为 node-vX.Y.Z-darwin-<arch>/ 单层目录 → 整理为 runtime/node
		src := filepath.Join(runtimeDir(), "node-"+macNodeVersion+"-darwin-"+macArch())
		if err := os.Rename(src, nodeDir()); err != nil && !fileExists(nodeBin()) {
			return fmt.Errorf("整理 Node.js 目录失败：%w", err)
		}
	}
	if !pnpmAvailable() {
		if err := installPnpmMirrors(splash); err != nil {
			return err
		}
		if err := writePnpmWrapper(); err != nil {
			return fmt.Errorf("生成 pnpm 启动包装失败：%w", err)
		}
	}
	refreshEnvPath()
	return nil
}

// installPnpmMirrors 用便携 npm 安装 pnpm：registry 多镜像自动切换（npmRegistryBases）；
// 收紧 npm 自身 fetch 超时/重试，让慢源快速失败并切换（npm 默认 5 分钟×多次重试会“假超时”）。
func installPnpmMirrors(splash *SplashState) error {
	npm := filepath.Join(nodeDir(), "bin", "npm")
	registries := npmRegistryBases()
	var errs []string
	for i, reg := range registries {
		splash.Update(fmt.Sprintf("正在安装 pnpm 包管理器（registry %d/%d：%s）…",
			i+1, len(registries), urlHost(reg)), 0.26)
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
		cmd := exec.CommandContext(ctx, npm, "install", "-g", "pnpm@"+macPnpmVersion,
			"--prefix", runtimeDir(), "--loglevel", "error")
		cmd.Env = append(os.Environ(),
			"PATH="+filepath.Join(nodeDir(), "bin")+string(os.PathListSeparator)+os.Getenv("PATH"),
			"npm_config_registry="+reg,
			"npm_config_fetch_timeout=20000", // 单次 fetch 20s 即失败（而非默认 5 分钟挂起）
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
			return nil
		}
		log.Printf("pnpm install via registry %q failed: %v", reg, err)
		errs = append(errs, fmt.Sprintf("%s: %v", reg, err))
	}
	return fmt.Errorf("安装 pnpm 失败（已尝试 %d 个 registry）：%s（日志：%s）",
		len(registries), strings.Join(errs, "；"), unifiedLogPath())
}

func macArch() string {
	if runtime.GOARCH == "arm64" {
		return "arm64"
	}
	return "x64"
}

// runTarXzf 用系统 tar 解压（macOS 自带 bsdtar，支持 .tar.gz）。
func runTarXzf(tgz, dest string) error {
	cmd := exec.Command("tar", "-xzf", tgz, "-C", dest)
	hideCmdWindow(cmd)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%w: %s", err, string(out))
	}
	return nil
}

// writePnpmWrapper npm -g --prefix 生成的 pnpm 是 node 脚本 shim，依赖 PATH 里的 node；
// 覆盖为固定调用便携 node 的 sh 包装，保证任意启动场景（含开机自启、无 PATH 刷新）都可执行。
func writePnpmWrapper() error {
	cjs := filepath.Join(runtimeDir(), "lib", "node_modules", "pnpm", "bin", "pnpm.cjs")
	if !fileExists(cjs) {
		return fmt.Errorf("未找到已安装的 pnpm：%s", cjs)
	}
	script := "#!/bin/sh\nexec %s %s \"$@\"\n"
	content := fmt.Sprintf(script, shellQuote(nodeBin()), shellQuote(cjs))
	p := pnpmWrapper()
	// npm -g 生成的 pnpm 是指向 pnpm.cjs 的符号链接：先删除，避免 WriteFile 沿链接覆写包文件
	_ = os.Remove(p)
	if err := os.WriteFile(p, []byte(content), 0o755); err != nil {
		return err
	}
	return os.Chmod(p, 0o755)
}

// shellQuote 用 %q 生成 POSIX 双引号字面量（路径含空格时安全）。
func shellQuote(p string) string {
	return fmt.Sprintf("%q", p)
}

// refreshEnvPath 把便携 node/pnpm 目录加入当前进程 PATH（覆盖子进程；不做用户级持久化，
// node/pnpm 均以绝对路径/包装脚本调用，不依赖 PATH）。
func refreshEnvPath() {
	if !fileExists(nodeBin()) {
		return
	}
	dirs := []string{filepath.Join(nodeDir(), "bin"), runtimeDir()}
	cur := os.Getenv("PATH")
	for _, d := range dirs {
		if !strings.Contains(cur, d) {
			if cur == "" {
				cur = d
			} else {
				cur = d + string(os.PathListSeparator) + cur
			}
		}
	}
	os.Setenv("PATH", cur)
}

// hideCmdWindow macOS 无窗口概念，占位实现。
func hideCmdWindow(cmd *exec.Cmd) {}

func trayIconData() []byte {
	// macOS 菜单栏需要 PNG；从 ICO 中提取最大尺寸的 PNG 条目。
	return extractLargestPNG(iconData)
}

// setTemplateIcon macOS：菜单栏使用模板图标（自动适配深浅色）。
func setTemplateIcon() {
	systray.SetTemplateIcon(iconDataTemplate, extractLargestPNG(iconData))
}

// startIconThemeWatch macOS：菜单栏模板图标由系统自动适配深浅色，无需监听主题。
func startIconThemeWatch() {}

func startServer() (bool, <-chan error) {
	// 防御性检查：目录必须存在，否则 cmd.Dir 指向无效目录会导致 fork 失败
	if !isNpmHarnessReady() {
		if _, err := os.Stat(filepath.Join(harnessDir, "package.json")); err != nil {
			log.Printf("harness not found at %s: %v", harnessDir, err)
			return false, nil
		}
	}

	var cmd *exec.Cmd
	// trustedHostArgs 把配置里声明的额外信任地址透传给 dsh web（与 Windows 侧同语义）：
	// 经端口转发/隧道访问时，/api 的 Host/Origin 栅栏只认 loopback 与这些声明（缺了它界面能开、对话 403）。
	trustedHostArgs := trustedHostFlags()
	if isNpmHarnessReady() {
		// npm 预构建产物：直接用 node 启动 @deepseek-ai/dsh 入口
		bin := filepath.Join(harnessDir, "node_modules", "@deepseek-ai", "dsh", "lib", "bin.js")
		args := append([]string{bin, "web", "--no-open", "--host", "127.0.0.1", "--port", strconv.Itoa(port)}, trustedHostArgs...)
		cmd = exec.Command(nodeCmd(), args...)
	} else {
		// 源码 checkout：pnpm dsh web
		cmd = exec.Command("sh", "-c", fmt.Sprintf("%s dsh web --port %d --no-open %s",
			pnpmCmd(), port, strings.Join(trustedHostArgs, " ")))
	}
	cmd.Dir = harnessDir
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
	from := logSizeOrZero()             // 本次启动前的日志长度（访问链接优先从 server.log 捕获，见 captureStartedTokenURL）
	if err := cmd.Start(); err != nil {
		if logFile != nil {
			_ = logFile.Close()
		}
		log.Printf("failed to start server: %v", err)
		return false, nil
	}
	if logFile != nil {
		_ = logFile.Close() // 子进程已持有自己的副本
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
	if serverCmd != nil && serverCmd.Process != nil {
		_ = serverCmd.Process.Kill() // 本进程拉起的 node 直接 SIGKILL
		serverCmd = nil
	}
	// 终止监听本端口的 dsh web 进程（即使不是本应用启动的）：SIGTERM 优雅退出，
	// 轮询等待端口释放；仍存活（忽略信号/子进程接管端口）时 SIGKILL 兜底。
	// 旧进程未退出会让 restartAndVerifyServer 误判「端口已有可用服务」而跳过重启，
	// 插件重选/更新/导入的新配置永不加载（mac 实证「重选后依旧没进 harness」的候选根因）。
	for i := 0; i < 10; i++ {
		pid, err := findListenerPID(port)
		if err != nil {
			return
		}
		if pid == os.Getpid() {
			return // 防御：绝不把 SIGTERM 发给自己
		}
		if i == 0 {
			log.Printf("killing listener pid=%d on port %d", pid, port)
		}
		_ = syscall.Kill(pid, syscall.SIGTERM)
		time.Sleep(200 * time.Millisecond)
	}
	if pid, err := findListenerPID(port); err == nil && pid != os.Getpid() {
		log.Printf("listener pid=%d still alive after SIGTERM, force SIGKILL", pid)
		_ = syscall.Kill(pid, syscall.SIGKILL)
	}
}

func findListenerPID(port int) (int, error) {
	// 只匹配 LISTEN。不能只用 `lsof -ti :PORT`：那会把“连到该端口”的客户端（浏览器、本应用的健康探测）
	// 也算进来，killServer 轮询时可能把 SIGTERM 发给自己或浏览器（现场：点「重启生效」后托盘退出）。
	out, err := exec.Command("lsof", "-nP", "-tiTCP:"+strconv.Itoa(port), "-sTCP:LISTEN").Output()
	if err != nil {
		return 0, err
	}
	s := strings.TrimSpace(string(out))
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	pid, err := strconv.Atoi(s)
	if err != nil {
		return 0, fmt.Errorf("no listener on port %d", port)
	}
	return pid, nil
}

// killProcessTreePID macOS 尽力终止指定 PID 及其子进程（pkill -P 终止直接子进程 + SIGTERM
// 自身；与 Windows 的 taskkill /T 对应，深度进程树按尽力而为）。
func killProcessTreePID(pid int) {
	if pid <= 0 {
		return
	}
	log.Printf("killing process tree pid=%d", pid)
	_ = exec.Command("pkill", "-TERM", "-P", strconv.Itoa(pid)).Run()
	_ = syscall.Kill(pid, syscall.SIGTERM)
}

func openBrowser(url string) {
	cmd := exec.Command("open", url)
	if err := cmd.Start(); err != nil {
		log.Printf("open browser failed: %v", err)
		return
	}
	trackChildProcess(cmd.Process)
}

// downloadsDir macOS：默认 ~/Downloads（无系统级重定向场景）。
func downloadsDir() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, "Downloads")
}

// openDir macOS：用 Finder 打开目录（open <dir>）。
func openDir(dir string) {
	cmd := exec.Command("open", dir)
	if err := cmd.Start(); err != nil {
		log.Printf("open dir failed: %v", err)
		return
	}
	trackChildProcess(cmd.Process)
}

// revealFile macOS：Finder 中打开文件所在目录并选中该文件（open -R <path>）。
func revealFile(path string) {
	cmd := exec.Command("open", "-R", path)
	if err := cmd.Start(); err != nil {
		log.Printf("reveal failed: %v", err)
		openDir(filepath.Dir(path))
		return
	}
	trackChildProcess(cmd.Process)
}

// openFile macOS：用系统默认应用打开文件（open <path>）。
//
// macOS 的 open 只把请求转交 LaunchServices 就立即退出，退出码才是真实结果，
// 因此必须等它退出后再判定：只 Start 不 Wait 时，「本机没有应用认领该类型」
// （kLSApplicationNotFoundErr）会被当成成功，界面既不报错也不给回退入口，
// 用户表现为「点击/双击毫无反应」（2026-10-15 现场）。
func openFile(path string) error {
	p := strings.TrimSpace(path)
	if p == "" {
		return errors.New("文件不存在")
	}
	if _, err := os.Stat(p); err != nil {
		return err
	}
	return openAndWait(p)
}

// openFileWith macOS：弹出系统原生「选择应用程序」面板（Standard Additions 的
// choose application，与 Finder 的「打开方式 → 其他…」是同一个面板），再用所选应用打开。
// 面板由 osascript 自己呈现，不需要「自动化」权限；打开动作仍由本进程 exec 完成，
// 文件路径不拼进脚本，避免注入与转义问题。用户取消时静默（与 Windows ERROR_CANCELLED 同一语义）。
func openFileWith(path string) error {
	p := strings.TrimSpace(path)
	if p == "" {
		return errors.New("文件不存在")
	}
	if _, err := os.Stat(p); err != nil {
		return err
	}
	app, err := chooseApplication()
	if err != nil {
		return err
	}
	if app == "" {
		return errOpenCanceled
	}
	return openAndWait("-a", app, p)
}

// openWaitTimeout open 的等待上限：正常毫秒级返回；超时说明 LaunchServices 迟迟未回，
// 此时请求已交给系统，不再继续阻塞界面（界面是同步等待本函数的）。
const openWaitTimeout = 20 * time.Second

// openAndWait 执行 open 并等它退出，失败时用 stderr 还原原因。
func openAndWait(args ...string) error {
	cmd := exec.Command("open", args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return err
	}
	trackChildProcess(cmd.Process)
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			return openFailure(stderr.String(), err)
		}
		return nil
	case <-time.After(openWaitTimeout):
		return nil
	}
}

// openFailure 把 LaunchServices 的报错转成用户可照着做的提示。
// kLSApplicationNotFoundErr(-10814)：本机没有任何应用认领该文件类型（例如未装 Markdown
// 应用时的 .md），界面见到本错误会显示「选择打开方式」入口。
func openFailure(stderr string, err error) error {
	s := strings.TrimSpace(stderr)
	if strings.Contains(s, "kLSApplicationNotFoundErr") || strings.Contains(s, "No application knows how to open") {
		return errors.New(T("本机没有可打开该文件的应用，请选择打开方式"))
	}
	if s != "" {
		return errors.New(s)
	}
	return err
}

// chooseApplication 弹出系统原生「选择应用程序」面板，返回所选应用路径；用户取消返回空串。
func chooseApplication() (string, error) {
	// 弹窗前先把应用激活到前台：面板若落在后台，用户会以为「点了没反应」
	// （docs/DESIGN.md 第 6 节：任何弹窗都必须自动前台）。
	ensureMainWindowForeground()
	script := fmt.Sprintf(`POSIX path of (choose application with title %s with prompt %s as alias)`,
		asQuote(T("选择打开方式")), asQuote(T("选择用于打开该文件的应用：")))
	cmd := exec.Command("osascript", "-e", script)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		s := strings.TrimSpace(stderr.String())
		// 用户在面板上取消：AppleScript 报 "User canceled. (-128)"，不是故障
		if strings.Contains(s, "User canceled") || strings.Contains(s, "(-128)") {
			return "", nil
		}
		if s != "" {
			return "", errors.New(s)
		}
		return "", fmt.Errorf("osascript: %w", err)
	}
	return strings.TrimSpace(string(out)), nil
}

// asQuote AppleScript 字符串字面量（内置固定文案，只需挡住引号与反斜杠）。
func asQuote(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	return `"` + strings.ReplaceAll(s, `"`, `\"`) + `"`
}

func launchAgentPlistPath() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, "Library", "LaunchAgents", launchAgentLabel+".plist")
}

// autostartLaunchTarget 自启动目标：当前可执行文件所在 .app 包目录（发布形态）。
// 裸二进制（开发构建，不在 .app 内）没有 bundle/LSUIElement 上下文，经 launchd 直接
// 启动会异常（正是旧版"开机自启失效"根因），此时返回 "" 由调用方给出明确报错。
func autostartLaunchTarget() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	return appBundleDir(exe)
}

// launchAgentLoaded 校验 launchd 是否已注册本登录项：
// plist 文件存在 ≠ 已注册（launchctl load 失败/被系统移除时会"假启用"）。
// macOS 10.10+ 的 gui/<uid> 域可用 launchctl print 校验。
func launchAgentLoaded() bool {
	err := exec.Command("launchctl", "print",
		fmt.Sprintf("gui/%d/%s", os.Getuid(), launchAgentLabel)).Run()
	return err == nil
}

func isAutostartEnabled() bool {
	if _, err := os.Stat(launchAgentPlistPath()); err != nil {
		return false
	}
	return launchAgentLoaded()
}

// autostartPlistContent 生成 LaunchAgent plist：
//   - ProgramArguments 用 /usr/bin/open 打开 .app（open 经 LaunchServices 正常启动应用，
//     LSUIElement/bundle 上下文完整），后续 --args --autostart 传给应用保持静默逻辑；
//   - LimitLoadToSessionType=Aqua：仅图形登录会话加载（避免 SSH 等非 GUI 域误启动）；
//   - RunAtLoad：登录即启动。
func autostartPlistContent(bundle string) string {
	esc := func(s string) string {
		r := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")
		return r.Replace(s)
	}
	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key><string>%s</string>
	<key>ProgramArguments</key>
	<array>
		<string>/usr/bin/open</string>
		<string>%s</string>
		<string>--args</string>
		<string>--autostart</string>
	</array>
	<key>RunAtLoad</key><true/>
	<key>LimitLoadToSessionType</key><string>Aqua</string>
	<key>ProcessType</key><string>Interactive</string>
</dict>
</plist>
`, launchAgentLabel, esc(bundle))
}

// writeLaunchAgentPlist 幂等写入登录项 plist（内容未变时跳过写盘）。
// 供 main() 启动自愈调用：老用户残留的"裸二进制直接 exec"旧 plist 在此升级为
// open .app 形态——只写文件即可，下次登录 launchd 从磁盘加载即生效；
// 不能在自愈里 bootout（若当前进程正由该 launchd job 启动会被自杀）。
func writeLaunchAgentPlist() error {
	bundle := autostartLaunchTarget()
	if bundle == "" {
		return fmt.Errorf("当前为非 .app 开发构建，无法注册开机自启动（请使用发布的 dsh-systray.app）")
	}
	content := autostartPlistContent(bundle)
	if cur, err := os.ReadFile(launchAgentPlistPath()); err == nil && string(cur) == content {
		return nil
	}
	if err := os.WriteFile(launchAgentPlistPath(), []byte(content), 0o644); err != nil {
		return fmt.Errorf("写入登录启动项失败：%w", err)
	}
	return nil
}

func enableAutostart() error {
	if err := writeLaunchAgentPlist(); err != nil {
		return err
	}
	// 立即注册生效：launchctl load 已废弃（且旧 job 内容在内存中不随文件刷新），
	// 现代 API 为 bootout（幂等忽略"未加载"）+ bootstrap 到 gui/<uid> 域。
	_ = exec.Command("launchctl", "bootout",
		fmt.Sprintf("gui/%d/%s", os.Getuid(), launchAgentLabel)).Run()
	if out, err := exec.Command("launchctl", "bootstrap",
		fmt.Sprintf("gui/%d", os.Getuid()), launchAgentPlistPath()).CombinedOutput(); err != nil {
		return fmt.Errorf("注册登录启动项失败：%v：%s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func disableAutostart() error {
	_ = exec.Command("launchctl", "bootout",
		fmt.Sprintf("gui/%d/%s", os.Getuid(), launchAgentLabel)).Run()
	if err := os.Remove(launchAgentPlistPath()); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("删除登录启动项失败：%w", err)
	}
	return nil
}

// startSignalHandling macOS：launchd 注销/系统关机路径会对进程发 SIGTERM（SIGINT 为兜底）。
// 捕获后保留后台服务并优雅退出：跳过交互询问、走 Wails onShutdown 清理路径；
// 应用退出早期（appCtx 未就绪）直接退出。Windows 无此需求（WM_QUERYENDSESSION 自理）。
func startSignalHandling() {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGTERM, syscall.SIGINT)
	go func() {
		s := <-ch
		log.Printf("received signal %v: graceful quit, server kept running", s)
		keepServerRunning.Store(true)
		quitRequested.Store(true)
		if appCtx != nil {
			wruntime.Quit(appCtx)
		} else {
			os.Exit(0)
		}
	}()
}

func runInstaller() {
	tmp := filepath.Join(os.TempDir(), "dsh-systray-install-prereqs.sh")
	script := strings.ReplaceAll(string(installScript), "{{HARNESS_DIR}}", harnessDir)
	if err := os.WriteFile(tmp, []byte(script), 0o755); err != nil {
		log.Printf("write installer failed: %v", err)
		showMessageBox(T("检测到缺少运行依赖，但无法写入安装脚本。"), appName)
		return
	}
	cmd := exec.Command("sh", tmp)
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
	lockPath := filepath.Join(os.TempDir(), "dsh-systray.lock")
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return func() {}, true
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		return func() {}, false
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}, true
}

func escapeAppleScript(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "\r", " ")
	return s
}

func runAppleScript(script string) (string, error) {
	tmp := filepath.Join(os.TempDir(), "dsh-systray-osascript.scpt")
	if err := os.WriteFile(tmp, []byte(script), 0o644); err != nil {
		return "", err
	}
	defer os.Remove(tmp)
	out, err := exec.Command("osascript", tmp).Output()
	return string(out), err
}

// desktopQuitAppleScriptTimeout 重置时「请应用优雅退出」的等待上限：应用弹确认框/无响应时，
// 不能让 osascript 无限挂住（现场曾卡在 quit 上，后续强杀根本没机会执行）。
const desktopQuitAppleScriptTimeout = 4 * time.Second

// quitDesktopAppGracefully 用 AppleScript 请求桌面端退出，超时即放弃（由调用方转强杀）。
func quitDesktopAppGracefully(name string) error {
	script := fmt.Sprintf("tell application %q to quit", name)
	tmp := filepath.Join(os.TempDir(), fmt.Sprintf("dsh-systray-quit-%d.scpt", os.Getpid()))
	if err := os.WriteFile(tmp, []byte(script), 0o644); err != nil {
		return err
	}
	defer os.Remove(tmp)
	ctx, cancel := context.WithTimeout(context.Background(), desktopQuitAppleScriptTimeout)
	defer cancel()
	return exec.CommandContext(ctx, "osascript", tmp).Run()
}

func showMessageBox(text, caption string) {
	script := fmt.Sprintf(`display dialog "%s" with title "%s" buttons {"确定"} default button "确定"`, escapeAppleScript(text), escapeAppleScript(caption))
	_, _ = runAppleScript(script)
}

// askStopServer 退出前询问是否停止后台 Web 服务：0=停止并退出，1=保留服务，-1=取消退出。
func askStopServer() int {
	stopLabel := T("确定")
	keepLabel := T("保留后台服务")
	script := fmt.Sprintf(`display dialog "%s" with title "%s" buttons {%q, %q} default button %q`,
		escapeAppleScript(T("是否停止后台 Web 服务？确定将停止服务并退出；保留后台服务仅关闭托盘，服务继续运行。")), appName, stopLabel, keepLabel, stopLabel)
	out, err := runAppleScript(script)
	if err != nil {
		return -1
	}
	if strings.Contains(out, stopLabel) {
		return 0
	}
	if strings.Contains(out, keepLabel) {
		return 1
	}
	return -1
}

func showReadyPrompt(url string) {
	// 截图/演示模式抑制就绪弹窗（见 platform_windows.go 同注释）。
	if shotMode || os.Getenv("DSH_SYSTRAY_SHOW_WINDOW") == "1" {
		return
	}
	// 询问文案随启动方式切换：desktop 下「打开」指向官方桌面端（见 desktop_app.go）。
	msg := T("DeepSeek Harness 服务已就绪。是否立即打开 Web UI？")
	if launchTargetIsDesktop() {
		msg = T("DeepSeek Harness 服务已就绪。是否立即打开 Desktop UI？")
	}
	script := fmt.Sprintf(`display dialog "%s" with title "%s" buttons {"打开", "取消"} default button "打开"`, escapeAppleScript(msg), appName)
	out, err := runAppleScript(script)
	if err == nil && strings.Contains(out, "打开") {
		openDefaultUI()
	}
}

// askGitHubAuth 私有仓库插件的 GitHub 授权确认：true=用户点「登录 GitHub」。
// 文案由调用方（gh.go）给出；按钮顺序与其它询问弹窗一致（主操作在右，回车默认执行）。
func askGitHubAuth(msg string) bool {
	login := T(ghLoginLabel)
	script := fmt.Sprintf(`display dialog "%s" with title "%s" buttons {%q, %q} default button %q`,
		escapeAppleScript(msg), appName, T("取消"), login, login)
	out, err := runAppleScript(script)
	if err != nil {
		return false
	}
	return strings.Contains(out, login)
}

// askUpdateDialog 提示用户发现新版本：true=立即更新。
func askUpdateDialog(newVer string) bool {
	msg := TF("发现新版本 %s（当前版本 %s）。\n是否立即下载并更新？", withV(newVer), withV(appVersion))
	updateNow := T("立即更新")
	script := fmt.Sprintf(`display dialog "%s" with title "%s" buttons {%q, %q} default button %q`,
		escapeAppleScript(msg), appName, T("稍后"), updateNow, updateNow)
	out, err := runAppleScript(script)
	if err != nil {
		return false
	}
	return strings.Contains(out, updateNow)
}

// askUpdateHarness 提示用户 DeepSeek Harness 有新版本：true=先更新 Harness。
func askUpdateHarness(newVer, curVer string) bool {
	msg := TF("DeepSeek Harness 有新版本 %s（当前 %s）。\n是否先更新 Harness？", withV(newVer), withV(curVer))
	updLabel := T("更新 Harness")
	script := fmt.Sprintf(`display dialog "%s" with title "%s" buttons {%q, %q} default button %q`,
		escapeAppleScript(msg), appName, T("稍后"), updLabel, updLabel)
	out, err := runAppleScript(script)
	if err != nil {
		return false
	}
	return strings.Contains(out, updLabel)
}

// askApplyPendingChanges 关闭/隐藏设置窗口前询问是否立即应用待应用变更（Harness 更新/插件变更）：
// true=立即应用。harnessKind：""=无，web=Harness 更新，desktop=桌面端更新。
func askApplyPendingChanges(n int, harnessKind string) bool {
	msg := TF("有 %d 项插件变更尚未应用。是否现在应用并重启服务？", n)
	applyLabel := T("立即应用并重启")
	if harnessKind == "desktop" {
		msg = TF("有 %d 项变更尚未应用（含桌面端更新）。是否现在应用？", n)
		applyLabel = T("立即应用")
	} else if harnessKind != "" {
		msg = TF("有 %d 项变更尚未应用（含 Harness 更新）。是否现在应用？", n)
		applyLabel = T("立即应用")
	}
	script := fmt.Sprintf(`display dialog "%s" with title "%s" buttons {%q, %q} default button %q`,
		escapeAppleScript(msg), appName, T("稍后"), applyLabel, applyLabel)
	out, err := runAppleScript(script)
	if err != nil {
		return false
	}
	return strings.Contains(out, applyLabel)
}

// askMoveOverwriteLocal 文件同步「移动」时目标已有同名且内容不同的文件：true=覆盖。
// 覆盖后目标原内容不再保留副本，因此默认按钮放在「取消」上（误点不会丢数据）。
func askMoveOverwriteLocal(n int) bool {
	if shotMode {
		return true // 截图/演示模式不弹窗
	}
	ensureMainWindowForeground()
	msg := TF("目标位置已有 %d 个同名文件，内容与本机不同。覆盖后这些文件将被替换，不再保留副本。是否继续移动？", n)
	overwriteLabel := T("覆盖")
	script := fmt.Sprintf(`display dialog "%s" with title "%s" buttons {%q, %q} default button %q`,
		escapeAppleScript(msg), appName, T("取消"), overwriteLabel, T("取消"))
	out, err := runAppleScript(script)
	if err != nil {
		return false
	}
	return strings.Contains(out, overwriteLabel)
}

// askRestartServiceMac 重启后台服务前确认（macOS）：true=确认重新启动。
func askRestartServiceMac() bool {
	msg := escapeAppleScript(T("是否重启后台 Web 服务？\n重启期间 Web UI 会短暂不可用。"))
	restartLabel := T("重新启动")
	script := fmt.Sprintf(`display dialog "%s" with title "%s" buttons {%q, %q} default button %q`, msg, appName, T("取消"), restartLabel, restartLabel)
	out, err := runAppleScript(script)
	if err != nil {
		return false
	}
	return strings.Contains(out, restartLabel)
}

// replaceAndRelaunch 替换当前 .app 并重启（自定义更新方案的辅助工具思路）：
// 写入一个等待 2 秒的 shell 脚本，由它在本进程退出后 rm 旧 .app、mv 新 .app、open 重新打开。
func replaceAndRelaunch(newApp string) error {
	cur, err := os.Executable()
	if err != nil {
		return fmt.Errorf("无法定位当前程序路径：%w", err)
	}
	bundle := appBundleDir(cur)
	if bundle == "" {
		return fmt.Errorf("无法定位当前 .app 包路径")
	}
	if err := checkWritable(filepath.Dir(bundle)); err != nil {
		return fmt.Errorf("程序所在目录无写权限（%s）：%w", filepath.Dir(bundle), err)
	}
	script := "#!/bin/bash\nsleep 2\nrm -rf \"$2\"\nmv \"$1\" \"$2\"\nopen \"$2\"\n"
	scriptPath := filepath.Join(os.TempDir(), "dsh-systray-updater.sh")
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
		return err
	}
	cmd := exec.Command("sh", scriptPath, newApp, bundle)
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("启动更新脚本失败：%w", err)
	}
	// 与 Windows 对称：重启前主动释放单实例锁，避免新实例被误判重复运行。
	if singleInstanceRelease != nil {
		singleInstanceRelease()
	}
	log.Printf("update applied via helper, relaunching %s", bundle)
	os.Exit(0)
	return nil
}

// appBundleDir 从可执行文件路径向上查找 .app 包目录；未处于 .app 内时返回 ""。
func appBundleDir(exe string) string {
	d := filepath.Dir(exe)
	for {
		if strings.HasSuffix(strings.ToLower(d), ".app") {
			return d
		}
		parent := filepath.Dir(d)
		if parent == d {
			return ""
		}
		d = parent
	}
}

// checkWritable 探测目录可写性（用于更新前预检，避免替换静默失败）。
func checkWritable(dir string) error {
	f, err := os.CreateTemp(dir, ".dsh-systray-write-test-*")
	if err != nil {
		return err
	}
	name := f.Name()
	f.Close()
	return os.Remove(name)
}

// startUpdateApply macOS 保持进程内更新：下载 → 辅助脚本替换 .app → 自动重启。
// 进度经 splash 视图逐段刷新（下载百分比 → 校验 → 解压 → 替换重启），
// 关闭窗口时询问是否取消（askCancelUpdateMac），确认后 cancelActiveUpdate 中断下载。
func startUpdateApply(rel *latestRelease) {
	splash := startSplash(T("正在准备更新…"))
	splash.SetOnClose(func() bool {
		if askCancelUpdateMac() {
			log.Printf("update cancelled by user")
			cancelActiveUpdate()
			return true // 关闭进度窗口并中止
		}
		return false // 继续更新，不关闭窗口
	})
	err := downloadAndApplyUpdate(rel, func(text string, pct float64) {
		splash.Update(text, pct)
	})
	if err != nil {
		splash.Close()
		if errors.Is(err, context.Canceled) {
			log.Printf("update cancelled by user")
			emitUpdateDone(false, true, "")
			return // 用户取消，不做错误提示
		}
		log.Printf("update failed: %v", err)
		emitUpdateDone(false, false, err.Error())
		showMessageBox("更新失败：\n"+err.Error()+"\n\n请稍后重试，或前往 GitHub Releases 手动下载。", appName)
	}
}

// askCancelUpdateMac 关闭进度窗口时询问是否取消更新（AppleScript 对话框，与 Windows 对称）。
func askCancelUpdateMac() bool {
	msg := escapeAppleScript(T("是否取消更新？"))
	keep := T("继续更新")
	cancel := T("取消更新")
	script := fmt.Sprintf(`display dialog "%s" with title "%s" buttons {%q, %q} default button %q`, msg, appName, keep, cancel, keep)
	out, err := runAppleScript(script)
	if err != nil {
		return false
	}
	return strings.Contains(out, cancel)
}

// setClipboardText macOS：经 pbcopy 写入系统剪贴板（无原生剪贴板 syscall 封装）。
func setClipboardText(text string) error {
	cmd := exec.Command("pbcopy")
	cmd.Stdin = strings.NewReader(text)
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("pbcopy 失败：%w", err)
	}
	return nil
}

// ==================== 官方桌面端（macOS） ====================

// desktopAppBundleName 官方桌面端的应用包名（与 /Applications 下的 .app 同名）。
const desktopAppBundleName = desktopProductName + ".app"

// desktopCandidateBundles 官方桌面端的候选安装位置：系统应用目录与当前用户应用目录。
func desktopCandidateBundles() []string {
	out := []string{filepath.Join("/Applications", desktopAppBundleName)}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		out = append(out, filepath.Join(home, "Applications", desktopAppBundleName))
	}
	return out
}

// detectDesktopApp 识别官方桌面端是否安装：按候选 .app 路径探测，版本取 Info.plist 的
// CFBundleShortVersionString（文本 plist 直接解析；二进制 plist 回退 plutil）。
func detectDesktopApp() desktopAppInfo {
	for _, bundle := range desktopCandidateBundles() {
		info, ok := desktopAppFromBundle(bundle)
		if ok {
			return info
		}
	}
	return desktopAppInfo{}
}

// desktopAppFromBundle 读取 .app 包的安装事实。
func desktopAppFromBundle(bundle string) (desktopAppInfo, bool) {
	contents := filepath.Join(bundle, "Contents")
	plistPath := filepath.Join(contents, "Info.plist")
	if !fileExists(plistPath) {
		return desktopAppInfo{}, false
	}
	execName := ""
	version := ""
	if data, err := os.ReadFile(plistPath); err == nil {
		text := string(data)
		if v := parsePlistStringValue(text, "CFBundleShortVersionString"); v != "" {
			version = v
		}
		if e := parsePlistStringValue(text, "CFBundleExecutable"); e != "" {
			execName = e
		}
	}
	if version == "" {
		version = plutilStringValue(plistPath, "CFBundleShortVersionString")
	}
	if execName == "" {
		execName = plutilStringValue(plistPath, "CFBundleExecutable")
	}
	if execName == "" {
		execName = desktopProductName // 兜底：与官方 .app 内可执行文件名一致
	}
	exe := filepath.Join(contents, "MacOS", execName)
	if !fileExists(exe) {
		return desktopAppInfo{}, false
	}
	return desktopAppInfo{
		Installed:    true,
		Version:      version,
		Exe:          exe,
		DisplayPath:  bundle,
		ResourcesDir: filepath.Join(contents, "Resources"),
	}, true
}

// plutilStringValue 用 plutil 读 plist 字段（二进制 plist 的兜底路径）；失败返回空。
func plutilStringValue(plistPath, key string) string {
	out, err := exec.Command("plutil", "-extract", key, "raw", "-o", "-", plistPath).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// desktopAppBundlePath 从可执行文件路径取 .app 包路径（用于按整个 bundle 匹配进程）。
func desktopAppBundlePath(info desktopAppInfo) string {
	exe := strings.TrimSpace(info.Exe)
	if exe == "" {
		return ""
	}
	if idx := strings.Index(exe, ".app/Contents/"); idx >= 0 {
		return exe[:idx+len(".app")]
	}
	if idx := strings.Index(exe, ".app/"); idx >= 0 {
		return exe[:idx+len(".app")]
	}
	return ""
}

// desktopAppProcessPattern 进程匹配串：整个 .app/Contents/ 前缀。
// Electron 的 Helper/Framework 子进程命令行只含 bundle 内路径，按主可执行文件匹配会漏掉它们。
func desktopAppProcessPattern(info desktopAppInfo) string {
	if bundle := desktopAppBundlePath(info); bundle != "" {
		return bundle + "/Contents/"
	}
	return strings.TrimSpace(info.Exe)
}

// desktopAppProcessRunning 官方桌面端是否在运行：按整个 .app bundle 匹配进程，
// 主进程与 Electron 子进程任一存活都算在运行。
func desktopAppProcessRunning(info desktopAppInfo) bool {
	pattern := desktopAppProcessPattern(info)
	if pattern == "" {
		return false
	}
	return exec.Command("pgrep", "-f", pattern).Run() == nil
}

// killDesktopAppProcesses 结束官方桌面端进程（重置前主动退出：清数据不被文件占用、
// 安装程序也要求桌面端已退出）。先按应用名请它优雅退出（应用自己保存状态），
// 仍在运行则按可执行文件路径强杀（Electron 子进程同路径，一并退出）。
func killDesktopAppProcesses(info desktopAppInfo) error {
	name := strings.TrimSpace(desktopProductName)
	if err := quitDesktopAppGracefully(name); err != nil {
		log.Printf("desktop reset: quit %s via AppleScript failed: %v", name, err)
	}
	if waitDesktopAppStopped(info, desktopKillGraceTimeout) == nil {
		return nil
	}
	target := desktopAppProcessPattern(info)
	if target == "" {
		target = name
	}
	// 先 SIGTERM 整个 bundle（主进程 + Electron Helper）。旧实现只匹配主可执行文件，
	// 主进程退出后 Helper 仍存活，重置会误报「未能结束桌面端」。
	out, err := exec.Command("pkill", "-f", target).CombinedOutput()
	if err != nil && desktopAppProcessRunning(info) {
		log.Printf("desktop reset: pkill -f %s failed: %v（%s）", target, err, strings.TrimSpace(string(out)))
	} else {
		log.Printf("desktop reset: pkill -f %s", target)
	}
	if waitDesktopAppStopped(info, desktopKillForceWaitTimeout) == nil {
		return nil
	}
	log.Printf("desktop reset: %s still running after TERM, force killing", target)
	out, err = exec.Command("pkill", "-9", "-f", target).CombinedOutput()
	if err != nil && desktopAppProcessRunning(info) {
		return fmt.Errorf("强杀桌面端进程失败：%v（%s）", err, strings.TrimSpace(string(out)))
	}
	if waitDesktopAppStopped(info, desktopKillForceWaitTimeout) != nil {
		return fmt.Errorf("桌面端进程仍未退出")
	}
	return nil
}

// runDesktopInstallerSilent 用 DMG 覆盖安装到原 .app 路径（挂载 → 替换 → 卸载）：
// 装过的设备重置时直接用所选版本覆盖原路径，不再从头走安装向导。macOS 没有 NSIS 那套
// 「更新安装」开关，桌面端自带的更新器同样是「解包后原地替换 .app」（它用 zip，这里用带签名与
// 公证的 DMG，落地结果一致）。
// 先尝试直接替换（装在 ~/Applications 等可写位置时无需授权）；无写权限时（/Applications）
// 借系统授权对话框以管理员身份完成同样的替换。替换前先改名备份，失败原样还原。
func runDesktopInstallerSilent(installer, targetApp string, timeout time.Duration) error {
	p := strings.TrimSpace(installer)
	if p == "" || !fileExists(p) {
		return errors.New("安装包不存在")
	}
	targetApp = strings.TrimSpace(targetApp)
	if targetApp == "" || !strings.HasSuffix(targetApp, ".app") {
		return errors.New("未确定原安装路径（.app）")
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	mnt, err := os.MkdirTemp("", "dsh-desk-dmg-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(mnt)
	if out, aerr := exec.CommandContext(ctx, "hdiutil", "attach", "-nobrowse", "-quiet", "-mountpoint", mnt, p).CombinedOutput(); aerr != nil {
		return fmt.Errorf("挂载 DMG 失败：%v（%s）", aerr, strings.TrimSpace(string(out)))
	}
	defer func() { _ = exec.Command("hdiutil", "detach", "-quiet", mnt).Run() }()

	src := filepath.Join(mnt, filepath.Base(targetApp))
	if !fileExists(src) {
		return fmt.Errorf("DMG 内未找到 %s", filepath.Base(targetApp))
	}
	bak := targetApp + ".reset-bak"
	_ = os.RemoveAll(bak)
	if rerr := os.Rename(targetApp, bak); rerr != nil {
		// 无写权限：改走一次管理员授权（rm -rf 原包 → ditto 新包；失败时不留半装目录）
		script := fmt.Sprintf("do shell script \"rm -rf %s; ditto %s %s\" with administrator privileges",
			shellQuote(targetApp), shellQuote(src), shellQuote(targetApp))
		if _, aerr := runAppleScript(script); aerr != nil {
			return fmt.Errorf("覆盖安装失败（需要管理员授权）：%v", aerr)
		}
		log.Printf("desktop reset: replaced %s with administrator privileges", targetApp)
		return nil
	}
	if out, derr := exec.CommandContext(ctx, "ditto", src, targetApp).CombinedOutput(); derr != nil {
		_ = os.RemoveAll(targetApp)
		_ = os.Rename(bak, targetApp) // 还原原包，不留半装状态
		return fmt.Errorf("复制新版本失败：%v（%s）", derr, strings.TrimSpace(string(out)))
	}
	removeAllAsync(bak)
	log.Printf("desktop reset: replaced %s in place", targetApp)
	return nil
}

// launchDesktopApp 打开官方桌面端：未运行则启动；已运行则激活既有实例
// （open 对已运行应用即"激活"，不会产生第二个实例）。
//
// 不登记为派生子进程：托盘退出时不应连带结束桌面端（用户的任务要继续跑）。
func launchDesktopApp(info desktopAppInfo) error {
	target := strings.TrimSpace(info.DisplayPath)
	if target == "" {
		target = strings.TrimSpace(info.Exe)
	}
	if target == "" || !fileExists(target) {
		return errors.New("未找到桌面端应用")
	}
	cmd := exec.Command("open", target)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("open 失败：%v（%s）", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// launchInstallerFile 用系统默认方式打开安装包（macOS 下即挂载 DMG 供用户拖入应用目录）。
func launchInstallerFile(path string) error {
	p := strings.TrimSpace(path)
	if p == "" || !fileExists(p) {
		return errors.New("安装包不存在")
	}
	cmd := exec.Command("open", p)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("open 失败：%v（%s）", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// askLaunchDesktopInstaller 桌面端正在运行时的确认：替换 .app 前需要先退出桌面端。
// 本程序不代为强制结束（可能中断用户正在跑的任务），只把后果说清楚再交给用户决定。
func askLaunchDesktopInstaller(running bool) bool {
	if !running {
		return true
	}
	msg := T("官方桌面端正在运行。\n\n安装前请先退出桌面端（菜单栏图标 → 退出），否则替换应用可能失败。\n是否现在打开安装包？")
	launch := T("打开安装包")
	script := fmt.Sprintf(`display dialog "%s" with title "%s" buttons {%q, %q} default button %q`,
		escapeAppleScript(msg), appName, T("稍后"), launch, launch)
	out, err := runAppleScript(script)
	if err != nil {
		return false
	}
	return strings.Contains(out, launch)
}

// askUnofficialDesktop 下载第三方构建前的确认：默认按钮是「改用官方版本」，
// 取消返回 unofficialDialogCancel；用户拒绝时不下载第三方版本，由调用方回退官方候选。
func askUnofficialDesktop(officialVersion, unofficialVersion string) int {
	officialLabel := T("改用官方版本")
	installLabel := T("下载第三方构建")
	cancelLabel := T("取消")
	if strings.TrimSpace(officialVersion) == "" {
		officialVersion = "—"
	}
	msg := TF(T("官方已停止 Intel Mac 版本更新（官方 Intel 最新为 %s），第三方自动构建提供了更新的版本 %s。是否下载第三方构建？"),
		officialVersion, unofficialVersion)
	script := fmt.Sprintf(`display dialog "%s" with title "%s" buttons {%q, %q, %q} default button %q cancel button %q`,
		escapeAppleScript(msg), appName, officialLabel, installLabel, cancelLabel, officialLabel, cancelLabel)
	out, err := runAppleScript(script)
	if err != nil {
		return unofficialDialogCancel
	}
	if strings.Contains(out, installLabel) {
		return unofficialDialogInstall
	}
	if strings.Contains(out, officialLabel) {
		return unofficialDialogOfficial
	}
	return unofficialDialogCancel
}

// askStartService 官方桌面端不可用、启动方式回退 Web UI 时的询问：是否现在启动后台服务。
// 不静默拉起：desktop 形态下用户并没有在用网页端，服务要不要起由用户决定。
func askStartService() bool {
	msg := T("官方桌面端已不可用，启动方式已回退为 Web UI。\n\n是否现在启动后台服务？")
	start := T("启动服务")
	script := fmt.Sprintf(`display dialog "%s" with title "%s" buttons {%q, %q} default button %q`,
		escapeAppleScript(msg), appName, T("暂不启动"), start, start)
	out, err := runAppleScript(script)
	if err != nil {
		return false
	}
	return strings.Contains(out, start)
}

// askStopServiceForDrift 装上官方桌面端、启动方式切到 Desktop UI 时的询问：是否停掉后台 Web 服务。
// 与 askStartService 对称：桌面端自带引擎，端口上的服务只白占资源，但不静默杀掉用户可能正在用的会话。
func askStopServiceForDrift() bool {
	msg := T("已检测到官方桌面端，启动方式已切换为 Desktop UI。\n\n是否停止后台 Web 服务？（桌面端自带引擎，继续运行只会占用端口）")
	stop := T("停止服务")
	script := fmt.Sprintf(`display dialog "%s" with title "%s" buttons {%q, %q} default button %q`,
		escapeAppleScript(msg), appName, T("保留服务"), stop, stop)
	out, err := runAppleScript(script)
	if err != nil {
		return false
	}
	return strings.Contains(out, stop)
}

// askLaunchTargetDesktopMissing 配置为 Desktop UI 但未检测到官方桌面端时的询问。
// 返回 "install"（安装桌面端）/ "web"（改用 Web UI）/ "keep"（保持现状）。
func askLaunchTargetDesktopMissing() string {
	msg := T("启动方式设置为 Desktop UI，但本机未检测到官方桌面端。\n\n可以现在安装官方桌面端，或改用托盘自带的 Web UI。")
	install, useWeb, keep := T("安装桌面端"), T("改用 Web UI"), T("保持现状")
	script := fmt.Sprintf(`display dialog "%s" with title "%s" buttons {%q, %q, %q} default button %q`,
		escapeAppleScript(msg), appName, keep, useWeb, install, useWeb)
	out, err := runAppleScript(script)
	if err != nil {
		return "keep"
	}
	switch {
	case strings.Contains(out, install):
		return "install"
	case strings.Contains(out, useWeb):
		return "web"
	default:
		return "keep"
	}
}

// askLaunchTargetDesktopInstalled 配置为 Web UI 但检测到已安装官方桌面端时的询问。
// 返回 "desktop"（改用 Desktop UI）/ "keep"（保持现状）。
func askLaunchTargetDesktopInstalled() string {
	msg := T("启动方式设置为 Web UI，但本机已安装官方桌面端。\n\n是否改用 Desktop UI（官方桌面端）？")
	useDesktop, keep := T("改用 Desktop UI"), T("保持现状")
	script := fmt.Sprintf(`display dialog "%s" with title "%s" buttons {%q, %q} default button %q`,
		escapeAppleScript(msg), appName, keep, useDesktop, keep)
	out, err := runAppleScript(script)
	if err != nil {
		return "keep"
	}
	if strings.Contains(out, useDesktop) {
		return "desktop"
	}
	return "keep"
}

// askPortBlocked 后台服务端口不可用（被系统保留 / 被其它程序占用）时的询问。
// msg 由调用方（main.go 的 promptPortChange）拼好——文案与按钮都带端口号。
// 返回 "switch"（改用推荐端口并继续本次启动）/ "retry"（用户已自行处理，重新探测）/
// "logs"（打开日志目录）/ "keep"（暂不启动）。AppleScript 弹窗没有关闭按钮，
// 出错（Esc 等）按「暂不启动」处理。
func askPortBlocked(suggest int, msg string) string {
	switchBtn, retryBtn, logsBtn := TF("改用端口 %d", suggest), T("重试"), T("打开日志")
	script := fmt.Sprintf(`display dialog "%s" with title "%s" buttons {%q, %q, %q} default button %q`,
		escapeAppleScript(msg), appName, logsBtn, retryBtn, switchBtn, switchBtn)
	out, err := runAppleScript(script)
	if err != nil {
		return "keep"
	}
	switch {
	case strings.Contains(out, switchBtn):
		return "switch"
	case strings.Contains(out, retryBtn):
		return "retry"
	case strings.Contains(out, logsBtn):
		return "logs"
	}
	return "keep"
}

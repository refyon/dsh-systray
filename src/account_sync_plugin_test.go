package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeProfileFixture 造一个 profile 目录（package.json 带依赖与可选 bundles）。
func writeProfileFixture(t *testing.T, deps, bundles string) string {
	t.Helper()
	dir := t.TempDir()
	body := `{"name":"dsh-profile-web","private":true,` +
		`"dsh":{"profile":{"bundles":[` + bundles + `]}},` +
		`"dependencies":{` + deps + `}}`
	if err := os.WriteFile(filepath.Join(dir, "package.json"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func stubPluginImportCheck(t *testing.T, kind, reason string) {
	t.Helper()
	old := pluginImportCheckFn
	pluginImportCheckFn = func(string, string) (string, string) { return kind, reason }
	t.Cleanup(func() { pluginImportCheckFn = old })
}

// TestActivateSyncedPluginRegistersBundles 同步安装的插件必须写进 dsh.profile.bundles：
// harness 只加载激活清单里的插件，pnpm add 只写 dependencies——只装不登记就会出现
// 「关于页插件齐全、harness 会话设置→插件里找不到」（2026-09-21 现场问题）。
func TestActivateSyncedPluginRegistersBundles(t *testing.T) {
	dir := writeProfileFixture(t, `"pkg-a":"^1.0.0"`, `"@deepseek-ai/dsh-base"`)
	stubPluginImportCheck(t, "", "")

	if err := activateSyncedPlugin(dir, "pkg-a"); err != nil {
		t.Fatalf("登记应成功: %v", err)
	}
	names := profileBundleNames(dir)
	if len(names) != 1 || names[0] != "pkg-a" {
		t.Fatalf("插件应出现在激活清单（bundles）中，实际 %v", names)
	}
}

// TestActivateSyncedPluginClearsDisabledRecord 同步安装的插件若是「自动禁用」状态，
// 登记后必须解除禁用（否则装了也不会被加载）。
func TestActivateSyncedPluginClearsDisabledRecord(t *testing.T) {
	dir := t.TempDir()
	body := `{"name":"dsh-profile-web","dsh":{"profile":{"bundles":[],"disabledPlugins":{"pkg-a":"启动日志存在加载错误"}}},` +
		`"dependencies":{"pkg-a":"^1.0.0"}}`
	if err := os.WriteFile(filepath.Join(dir, "package.json"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	stubPluginImportCheck(t, "", "")

	if err := activateSyncedPlugin(dir, "pkg-a"); err != nil {
		t.Fatalf("登记应成功: %v", err)
	}
	if reason := profilePluginDisabledReason(dir, "pkg-a"); reason != "" {
		t.Fatalf("禁用记录应被清除，实际 %q", reason)
	}
	if names := profileBundleNames(dir); len(names) != 1 || names[0] != "pkg-a" {
		t.Fatalf("插件应写进激活清单，实际 %v", names)
	}
}

// TestActivateSyncedPluginRejectsBrokenEntry 入口确定性加载失败（求值类错误）的插件不得登记。
func TestActivateSyncedPluginRejectsBrokenEntry(t *testing.T) {
	dir := writeProfileFixture(t, `"pkg-a":"^1.0.0"`, `"@deepseek-ai/dsh-base"`)
	stubPluginImportCheck(t, "import-error", "does not provide an export named 'assertNever'")

	if err := activateSyncedPlugin(dir, "pkg-a"); err == nil {
		t.Fatal("入口加载失败应报错（由调用方回退快照）")
	}
}

// TestVerifySyncedPluginDefersHostDependency 宿主包缺失（预检环境必然报错）不判失败：
// 与导入流程的预检同口径，交启动校验裁决。
func TestVerifySyncedPluginDefersHostDependency(t *testing.T) {
	dir := writeProfileFixture(t, `"pkg-a":"^1.0.0"`, `"pkg-a"`)
	stubPluginImportCheck(t, "resolve-error", "Cannot find package '@deepseek-ai/dsh-home-paths' imported from x")

	if err := verifySyncedPluginLoadable(dir, "pkg-a"); err != nil {
		t.Fatalf("宿主包缺失应延后裁决（不算不兼容）：%v", err)
	}
}

// TestPluginApplySpecUsesExactTargetVersion 同步应用要按「账号里的目标版本」安装，而不是照搬
// 账号里的范围 spec：`pnpm add <name>@<范围>` 在锁定版本已满足该范围时不升级（pnpm 实测），
// 会让「重启生效」变成静默空操作、同一项无限回到待生效（2026-09-28 现场：另一台机器升到
// 1.7.40，本机反复应用仍是 1.7.35）。
func TestPluginApplySpecUsesExactTargetVersion(t *testing.T) {
	home := t.TempDir()
	t.Setenv("DSH_HOME", home)
	writeTestProfile(t, home, "web", map[string]string{"pkg-a": "1.7.35", "pkg-b": "1.7.40"},
		map[string]string{"pkg-a": "1.7.35", "pkg-b": "1.7.40"})
	dir := filepath.Join(home, "profiles", "web")

	cases := []struct {
		desc      string
		plugin    string
		value     pluginOpValue
		wantSpec  string
		wantExact string
		wantSkip  bool
	}{
		{"目标版本更新 → 按精确版本安装", "pkg-a",
			pluginOpValue{Action: "update", Spec: "^1.7.35", Source: "npm", Version: "1.7.40"}, "1.7.40", "1.7.40", false},
		{"版本已满足 → 仍用账号 spec", "pkg-a",
			pluginOpValue{Action: "update", Spec: "^1.7.35", Source: "npm", Version: "1.7.35"}, "^1.7.35", "", false},
		{"目标版本更旧 → 不改判（不降级）", "pkg-a",
			pluginOpValue{Action: "update", Spec: "^1.7.30", Source: "npm", Version: "1.7.30"}, "^1.7.30", "", false},
		{"未安装 → 按精确版本安装", "pkg-new",
			pluginOpValue{Action: "install", Spec: "^2.0.0", Source: "npm", Version: "2.0.3"}, "2.0.3", "2.0.3", false},
		{"github 来源不得换成 npm 精确版本", "pkg-a",
			pluginOpValue{Action: "update", Spec: "git+https://github.com/o/r.git", Source: "github", Version: "9.9.9"},
			"git+https://github.com/o/r.git", "", false},
		{"无 spec 时退回目标版本", "pkg-a",
			pluginOpValue{Action: "update", Source: "npm", Version: "1.7.40"}, "1.7.40", "1.7.40", false},
		// 2026-09-30 现场：记录 spec 是升级前的旧版本（1.7.35），Version 是新版本（本机已装 1.7.40）
		// ——版本维度已达标，照搬 spec 会把版本装回旧版本，必须跳过本次安装。
		{"记录 spec 与 Version 矛盾且本机已达标 → 跳过安装（不降级）", "pkg-b",
			pluginOpValue{Action: "update", Spec: "1.7.35", Source: "npm", Version: "1.7.40"}, "", "", true},
		// 同一类记录但本机尚未达标：按记录的 Version 精确升级（不能被旧 spec 带去装旧版本）。
		{"记录 spec 与 Version 矛盾且本机未达标 → 按 Version 升级", "pkg-a",
			pluginOpValue{Action: "update", Spec: "1.7.35", Source: "npm", Version: "1.7.40"}, "1.7.40", "1.7.40", false},
	}
	for _, c := range cases {
		spec, exact, skip := pluginApplySpec(dir, c.plugin, c.value)
		if spec != c.wantSpec || exact != c.wantExact || skip != c.wantSkip {
			t.Fatalf("%s：spec=%q exact=%q skip=%v，期望 %q/%q/%v",
				c.desc, spec, exact, skip, c.wantSpec, c.wantExact, c.wantSkip)
		}
	}
}

// TestVerifyInstalledTargetVersion 精确安装后的校验：没达到目标版本必须报错——否则「应用成功」
// 会把同一项交回漂移重判，用户看到的是「一直提示有 1 项待同步」却无从知道原因。
func TestVerifyInstalledTargetVersion(t *testing.T) {
	home := t.TempDir()
	t.Setenv("DSH_HOME", home)
	writeTestProfile(t, home, "web", map[string]string{"pkg-a": "1.7.35"},
		map[string]string{"pkg-a": "1.7.35"})
	dir := filepath.Join(home, "profiles", "web")

	if err := verifyInstalledTargetVersion(dir, "pkg-a", "1.7.35"); err != nil {
		t.Fatalf("版本已达标不应报错：%v", err)
	}
	if err := verifyInstalledTargetVersion(dir, "pkg-a", "1.7.40"); err == nil {
		t.Fatal("版本未达标必须报错（否则同一项会无限回到待生效）")
	}
}

// TestRemovePluginStripsBundleEntry 卸载必须同时摘除激活声明：残留会让服务启动报
// 「cannot resolve profile bundle」硬失败。
func TestRemovePluginStripsBundleEntry(t *testing.T) {
	dir := writeProfileFixture(t, `"pkg-a":"^1.0.0"`, `"@deepseek-ai/dsh-base","pkg-a"`)
	if err := stripProfileBundleEntry(dir, "pkg-a"); err != nil {
		t.Fatalf("摘除激活声明失败: %v", err)
	}
	if names := profileBundleNames(dir); len(names) != 0 {
		t.Fatalf("卸载后不应再出现在激活清单：%v", names)
	}
}

// stubProfilePnpm 让 profile 的 pnpm 命令变成 no-op（单测不真跑包管理器）。
func stubProfilePnpm(t *testing.T) {
	t.Helper()
	old := runProfileCmdFn
	runProfileCmdFn = func(string, string, ...string) error { return nil }
	t.Cleanup(func() { runProfileCmdFn = old })
}

// stubServiceStop 替换改 profile 前的停服动作并计数（返回读取计数的函数）。
func stubServiceStop(t *testing.T) func() int {
	t.Helper()
	old := stopServiceForProfileChange
	stops := 0
	stopServiceForProfileChange = func() { stops++ }
	t.Cleanup(func() { stopServiceForProfileChange = old })
	return func() int { return stops }
}

// TestInstallPluginSkipsServiceStopForDesktopProfile 回归 2026-10-09：同步 desktop profile 的
// 插件不得停掉托盘自己的后台服务——该 profile 的变更不做重启校验，服务被停掉就再也没人拉起
// （现场：点一次同步把 18080 的服务杀掉，用户只看到「跳过重启校验」，直到手动点「重启后台服务」）。
func TestInstallPluginSkipsServiceStopForDesktopProfile(t *testing.T) {
	oldPref := launchTargetPref
	launchTargetPref = launchTargetWeb
	t.Cleanup(func() { launchTargetPref = oldPref })

	dir := writeProfileFixture(t, `"pkg-a":"^1.0.0"`, `"@deepseek-ai/dsh-base"`)
	stubProfilePnpm(t)
	stubPluginImportCheck(t, "", "")
	stops := stubServiceStop(t)

	if err := installPluginIntoProfile(dir, "desktop", "pkg-a", "pkg-a@1.0.0"); err != nil {
		t.Fatalf("desktop profile 安装不应失败: %v", err)
	}
	if got := stops(); got != 0 {
		t.Fatalf("改 desktop profile 不该停托盘服务，实际停了 %d 次", got)
	}
	name := "pkg-a"
	if names := profileBundleNames(dir); len(names) != 1 || names[0] != name {
		t.Fatalf("插件仍应登记进激活清单，实际 %v", names)
	}
}

// TestInstallPluginStopsServiceForWebProfile web profile 变更仍按原语义停服 + 重启校验：
// 服务加载的就是这个 profile，不停服会因文件占用改名失败、新配置也不会被加载。
func TestInstallPluginStopsServiceForWebProfile(t *testing.T) {
	oldPref := launchTargetPref
	launchTargetPref = launchTargetWeb
	t.Cleanup(func() { launchTargetPref = oldPref })

	dir := writeProfileFixture(t, `"pkg-a":"^1.0.0"`, `"@deepseek-ai/dsh-base"`)
	stubProfilePnpm(t)
	stubPluginImportCheck(t, "", "")
	stops := stubServiceStop(t)
	oldVerify, oldReason := serverVerify, serverVerifyReason
	serverVerify = func() bool { return true }
	serverVerifyReason = func() (bool, string) { return true, "" }
	t.Cleanup(func() { serverVerify, serverVerifyReason = oldVerify, oldReason })

	if err := installPluginIntoProfile(dir, accountPluginProfile, "pkg-a", "pkg-a@1.0.0"); err != nil {
		t.Fatalf("web profile 安装不应失败: %v", err)
	}
	if got := stops(); got != 1 {
		t.Fatalf("改 web profile 应先停服一次，实际 %d 次", got)
	}
}

// TestRemovePluginSkipsServiceStopForDesktopProfile 卸载路径同一判据：desktop profile
// 的卸载同样不得停掉托盘服务。
func TestRemovePluginSkipsServiceStopForDesktopProfile(t *testing.T) {
	oldPref := launchTargetPref
	launchTargetPref = launchTargetWeb
	t.Cleanup(func() { launchTargetPref = oldPref })

	dir := writeProfileFixture(t, `"pkg-a":"^1.0.0"`, `"@deepseek-ai/dsh-base","pkg-a"`)
	stubProfilePnpm(t)
	stops := stubServiceStop(t)

	if err := removePluginFromProfile(dir, "desktop", "pkg-a"); err != nil {
		t.Fatalf("desktop profile 卸载不应失败: %v", err)
	}
	if got := stops(); got != 0 {
		t.Fatalf("卸载 desktop 插件不该停托盘服务，实际停了 %d 次", got)
	}
	if names := profileBundleNames(dir); len(names) != 0 {
		t.Fatalf("卸载后激活声明应摘除，实际 %v", names)
	}
}

// TestPluginDepArgTranslatesForeignMirrorTarball 账号记录里的中转 tarball 地址只对配置了同一
// mirrorBase 的机器可用：其它地址必须回到 GitHub 原点，否则 pnpm 会因缺少该 host 凭据 401
// （2026-12-06 现场：另一台机器把自建中转地址上报成插件 spec，本机「重启生效」永远失败）。
func TestPluginDepArgTranslatesForeignMirrorTarball(t *testing.T) {
	sha := "d980e21791df7c9a6d00fa5bed506c35941f9487"
	foreign := "https://other-mirror.example.com/p/refyon/restrict-discipline/tar.gz/" + sha
	old := mirrorBase
	t.Cleanup(func() { mirrorBase = old })

	// 本机未配置中转：任何中转地址都不能直接用。
	mirrorBase = ""
	if got := pluginDepArg("restrict-discipline", foreign); got != "github:refyon/restrict-discipline" {
		t.Fatalf("未配置中转时应回到 GitHub 原点，实际 %q", got)
	}
	// 本机配置的是另一个中转：地址不属于本机，同样不能用。
	mirrorBase = "https://mirror.example.com"
	if got := pluginDepArg("restrict-discipline", foreign); got != "github:refyon/restrict-discipline" {
		t.Fatalf("foreign 中转地址应回到 GitHub 原点，实际 %q", got)
	}
	// 非中转形态的 URL 保持原样。
	if got := pluginDepArg("pkg", "https://example.com/pkg-1.0.0.tgz"); got != "https://example.com/pkg-1.0.0.tgz" {
		t.Fatalf("普通 tarball URL 不应被改写，实际 %q", got)
	}
}

// TestPortablePluginSpecDropsLocalMirror 上报到账号的 spec 必须跨机可用：本机中转地址
// 还原成 github:owner/repo，否则对端会拿一个自己没凭据的地址去安装。
func TestPortablePluginSpecDropsLocalMirror(t *testing.T) {
	sha := "d980e21791df7c9a6d00fa5bed506c35941f9487"
	got := portablePluginSpec("https://mirror.example.com/p/refyon/restrict-discipline/tar.gz/" + sha)
	if got != "github:refyon/restrict-discipline" {
		t.Fatalf("中转地址应还原成 GitHub 原点，实际 %q", got)
	}
	if got := portablePluginSpec("github:refyon/restrict-discipline"); got != "github:refyon/restrict-discipline" {
		t.Fatalf("普通 spec 不应被改写，实际 %q", got)
	}
}

// TestAccountKeyTargetSatisfiedAcceptsMirrorTarballSpec 「本机已满足」必须按语义判断：
// 账号记录里的 spec 是别处的写法（中转地址），本机同 repo 同版本时不能判成待生效。
func TestAccountKeyTargetSatisfiedAcceptsMirrorTarballSpec(t *testing.T) {
	old := accountLocalPluginValueFn
	accountLocalPluginValueFn = func(profile, name string) (pluginOpValue, bool) {
		if profile != accountPluginProfile || name != "restrict-discipline" {
			return pluginOpValue{}, false
		}
		return pluginOpValue{Action: "update", Spec: "github:refyon/restrict-discipline", Source: "github", Version: "2.1.1"}, true
	}
	t.Cleanup(func() { accountLocalPluginValueFn = old })

	sha := "d980e21791df7c9a6d00fa5bed506c35941f9487"
	raw, err := json.Marshal(pluginOpValue{
		Action:  "update",
		Spec:    "https://dsh-mirror.example.com/p/refyon/restrict-discipline/tar.gz/" + sha,
		Source:  "github",
		Version: "2.1.1",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !accountKeyTargetSatisfied(accountPluginKey("restrict-discipline"), raw) {
		t.Fatal("本机同 repo 同版本、仅 spec 写法不同时应视为已满足（否则待生效永远清不掉）")
	}
}

// TestInstallPluginFallsBackToGitHubOrigin 中转地址安装失败（401/网络）时要回退 GitHub 原点：
// 中转只是加速通道，不能因为它的凭据问题让同步记录永远失败。
func TestInstallPluginFallsBackToGitHubOrigin(t *testing.T) {
	oldPref := launchTargetPref
	launchTargetPref = launchTargetWeb
	t.Cleanup(func() { launchTargetPref = oldPref })

	dir := writeProfileFixture(t, `"pkg-a":"^1.0.0"`, `"@deepseek-ai/dsh-base"`)
	stubPluginImportCheck(t, "", "")
	sha := "d980e21791df7c9a6d00fa5bed506c35941f9487"
	mirrorURL := "https://mirror.example.com/p/refyon/restrict-discipline/tar.gz/" + sha

	var calls [][]string
	oldRun := runProfileCmdFn
	runProfileCmdFn = func(_ string, _ string, args ...string) error {
		calls = append(calls, append([]string(nil), args...))
		if len(calls) == 1 {
			return errors.New("401 Unauthorized")
		}
		return nil
	}
	t.Cleanup(func() { runProfileCmdFn = oldRun })

	if err := installPluginIntoProfile(dir, "desktop", "pkg-a", mirrorURL); err != nil {
		t.Fatalf("回退 GitHub 原点成功后不应报错: %v", err)
	}
	if len(calls) != 2 {
		t.Fatalf("应执行两次 pnpm add，实际 %d 次: %v", len(calls), calls)
	}
	if got := calls[1][len(calls[1])-1]; got != "github:refyon/restrict-discipline" {
		t.Fatalf("回退参数 = %q, want github:refyon/restrict-discipline", got)
	}
}

// writeGitLockfile 在 profile 目录写一条 pnpm-lock 的 git 解析条目（模拟 pnpm 装完后的结果）。
func writeGitLockfile(t *testing.T, dir, name, repo, sha string) {
	t.Helper()
	line := "  " + name + "@git+https://github.com/" + repo + ".git#" + sha + ":\n"
	if err := os.WriteFile(filepath.Join(dir, "pnpm-lock.yaml"), []byte("packages:\n"+line), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestPluginApplySpecKeepsGitPin 固定 commit 的 git 记录要原样交给 pnpm（github:owner/repo#<sha> 幂等），
// 并在装后校验 commit：达不到就报错，别静默成功把同一项无限交回待生效。
func TestPluginApplySpecKeepsGitPin(t *testing.T) {
	home := t.TempDir()
	t.Setenv("DSH_HOME", home)
	writeTestProfile(t, home, "web", map[string]string{"pkg-a": "git+https://github.com/o/r.git"},
		map[string]string{"pkg-a": "1.5.1"})
	dir := filepath.Join(home, "profiles", "web")
	pin := strings.Repeat("a", 40)

	spec, exact, skip := pluginApplySpec(dir, "pkg-a",
		pluginOpValue{Action: "update", Spec: "github:o/r#" + pin, Source: "github", Version: "1.5.1"})
	if skip || exact != "" || spec != "github:o/r#"+pin {
		t.Fatalf("固定 commit 的记录应原样安装：spec=%q exact=%q skip=%v", spec, exact, skip)
	}

	writeGitLockfile(t, dir, "pkg-a", "o/r", strings.Repeat("b", 40))
	if err := verifyInstalledGitRef(dir, "pkg-a", pin); err == nil {
		t.Fatal("lockfile 里的 commit 与目标不符必须报错")
	}
	writeGitLockfile(t, dir, "pkg-a", "o/r", pin)
	if err := verifyInstalledGitRef(dir, "pkg-a", pin); err != nil {
		t.Fatalf("commit 一致时应通过：%v", err)
	}
}

// TestInstallPluginsIntoProfileBatchOneRestart 同环境的多条插件变更合并成一次 pnpm add 与一次停服重启
//（逐条装会在几十秒内反复重启服务，2026-12-08 现场）。
func TestInstallPluginsIntoProfileBatchOneRestart(t *testing.T) {
	oldPref := launchTargetPref
	launchTargetPref = launchTargetWeb
	t.Cleanup(func() { launchTargetPref = oldPref })

	dir := writeProfileFixture(t, `"pkg-a":"^1.0.0","pkg-b":"^2.0.0"`, `"@deepseek-ai/dsh-base"`)
	stubPluginImportCheck(t, "", "")
	stops := stubServiceStop(t)
	oldVerify, oldReason := serverVerify, serverVerifyReason
	serverVerify = func() bool { return true }
	serverVerifyReason = func() (bool, string) { return true, "" }
	t.Cleanup(func() { serverVerify, serverVerifyReason = oldVerify, oldReason })

	var calls [][]string
	oldRun := runProfileCmdFn
	runProfileCmdFn = func(_ string, _ string, args ...string) error {
		calls = append(calls, append([]string(nil), args...))
		return nil
	}
	t.Cleanup(func() { runProfileCmdFn = oldRun })

	err := installPluginsIntoProfileBatch(dir, accountPluginProfile, []pluginInstallTarget{
		{Name: "pkg-a", Dep: "pkg-a@1.0.0"},
		{Name: "pkg-b", Dep: "pkg-b@2.0.0"},
	})
	if err != nil {
		t.Fatalf("批量安装不应失败: %v", err)
	}
	if len(calls) != 1 {
		t.Fatalf("只应执行一次 pnpm add，实际 %d 次：%v", len(calls), calls)
	}
	if len(calls[0]) != 3 || calls[0][0] != "add" || calls[0][1] != "pkg-a@1.0.0" || calls[0][2] != "pkg-b@2.0.0" {
		t.Fatalf("pnpm 参数 = %v", calls[0])
	}
	if got := stops(); got != 1 {
		t.Fatalf("应只停服一次，实际 %d 次", got)
	}
	if names := profileBundleNames(dir); len(names) != 2 {
		t.Fatalf("两个插件都应登记进激活清单，实际 %v", names)
	}
}

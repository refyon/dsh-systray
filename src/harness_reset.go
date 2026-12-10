package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// refreshSyncAfterReset 重置收尾：把重置后的本机现状反映到同步状态（web 与 desktop 两个重置入口共用）。
//
// 用户决策（2026-10-09）：重置只清本机，**账号记录保持不变**——被清掉的插件仍以账号记录为目标状态，
// 同步页会立刻显示它们「待生效」，在任意机器点「立即同步 → 重启生效」即可装回来。这里只保证状态
// **立刻刷新**（而不是等下一轮后台同步的 20 分钟），并做两处本机侧处理：
//  1. 清掉被重置删掉的插件的安装台账（plugin-install-times）：包已不在，旧时刻不该再参与
//     「删除墓碑是否被更晚的安装盖过」的判定；
//  2. 先把版本变更上报入队（同步检查是「先推后拉」，先推才能避免把账号里的旧版本列成待生效），
//     再触发一次完整同步检查：重算待生效集合、对账本机插件现状，并广播 account:changed——
//     状态页与左侧小字立刻按重置后的现状显示。
//
// prevHarnessVersion 传重置开始前的版本（与 reportHarnessVersionIfChanged 同口径）。
func refreshSyncAfterReset(clearedPlugins bool, prevHarnessVersion string) {
	if clearedPlugins {
		pluginInstallTimeForgetAll()
	}
	if !accountLoggedIn() {
		return
	}
	reportHarnessVersionIfChanged(prevHarnessVersion)
	go accountBackgroundTickFn(context.Background())
}

// ==================== 重置 DeepSeek Harness ====================
// 常规页「重置 DeepSeek Harness」：停服后全新安装到用户从「重置目标版本」下拉选择的、
// 任意官方 npm 已发布版本（高于当前版本=升级重装、低于=降级回退，默认选中当前版本=
// 同版本重装；弹窗勾选清除会话/插件）。
// 弹窗打开时一次查证候选与默认目标，执行期不再触网查版本。弹窗警告后执行，
// 全程 splash 进度；重置后启动受阻时优先自动禁用不兼容用户插件换取新版启动，
// 仅核心故障才还原重置前的目录快照。

// removeInstalledPlugins 物理删除用户安装的插件（profiles 下各 profile）：
//  1. package.json：dependencies 与 dsh.profile.bundles 移除非 @deepseek-ai/* 的条目
//     （保留 harness 官方 bundle，插件注册信息一并清除，使 harness 不再加载它们）；
//  2. node_modules：删除所有非 @deepseek-ai 的顶层目录；.pnpm 私有存储只删非官方条目
//     （@deepseek-ai+* 官方包实体保留——官方顶层目录是指向它的符号链接，整删 .pnpm
//     会让官方 client bundle 悬空、harness web 加载插件清单时报 failed to load）。
//
// 返回被清理的 profile 目录数。调用前须已 killServer()（避免运行中占用文件）。
// 注意：本函数不可逆，符合「重置会丢失所有已安装插件」的警告语义。
func removeInstalledPlugins() (int, error) {
	home := dshHomeDir()
	if home == "" {
		return 0, fmt.Errorf("无法确定 harness 数据目录（DSH_HOME）")
	}
	profilesRoot := filepath.Join(home, "profiles")
	if _, err := os.Stat(profilesRoot); err != nil {
		return 0, nil // 从未安装任何 profile/插件
	}
	var dirs []string
	if entries, err := os.ReadDir(profilesRoot); err == nil {
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			if _, err := os.Stat(filepath.Join(profilesRoot, e.Name(), "package.json")); err == nil {
				dirs = append(dirs, filepath.Join(profilesRoot, e.Name()))
			}
		}
	}
	// 兼容旧布局：profiles/package.json（profiles 本身即 profile 根）
	if _, err := os.Stat(filepath.Join(profilesRoot, "package.json")); err == nil {
		dirs = append(dirs, profilesRoot)
	}
	cleaned := 0
	for _, dir := range dirs {
		if err := cleanProfilePlugins(dir); err != nil {
			return cleaned, fmt.Errorf("清理 profile %s 失败：%w", dir, err)
		}
		cleaned++
	}
	log.Printf("reset: removed installed plugins from %d profile(s)", cleaned)
	return cleaned, nil
}

// cleanProfilePlugins 清理单个 profile 目录中的用户插件（package.json 注册 + node_modules 文件）。
func cleanProfilePlugins(dir string) error {
	// 1) package.json：去掉非官方插件注册
	pj := filepath.Join(dir, "package.json")
	if data, err := os.ReadFile(pj); err == nil {
		var root map[string]interface{}
		if json.Unmarshal(data, &root) == nil {
			changed := false
			if deps, ok := root["dependencies"].(map[string]interface{}); ok {
				for k := range deps {
					if !isOfficialHarnessPkg(k) {
						delete(deps, k)
						changed = true
					}
				}
			}
			if dsh, ok := root["dsh"].(map[string]interface{}); ok {
				if prof, ok := dsh["profile"].(map[string]interface{}); ok {
					if bundles, ok := prof["bundles"].([]interface{}); ok {
						var keep []interface{}
						for _, b := range bundles {
							if s, ok := b.(string); ok && isOfficialHarnessPkg(s) {
								keep = append(keep, b)
							} else {
								changed = true
							}
						}
						prof["bundles"] = keep
					}
					// 同步清除用户插件的禁用记录（依赖已删除，记录无意义）
					if disabled, ok := prof["disabledPlugins"].(map[string]interface{}); ok {
						for k := range disabled {
							if !isOfficialHarnessPkg(k) {
								delete(disabled, k)
								changed = true
							}
						}
						if len(disabled) == 0 {
							delete(prof, "disabledPlugins")
						}
					}
				}
			}
			if changed {
				if out, err := json.MarshalIndent(root, "", "  "); err == nil {
					if err := os.WriteFile(pj, append(out, '\n'), 0o644); err != nil {
						return err
					}
				}
			}
		}
	}
	// 2) node_modules：删除非官方内容，但保持 @deepseek-ai 官方包实体完整：
	//   - 顶层：删除非 @deepseek-ai 目录（用户插件与其依赖闭包）；
	//   - .pnpm 私有存储：只删除非官方条目，保留 @deepseek-ai+*（官方包实体所在）。
	//     旧实现整删 .pnpm，顶层 @deepseek-ai/* 符号链接指向已删实体 → 悬空，
	//     harness web 拉官方 client bundle（如 dsh-client-ui-settings-plugin-inventory
	//     的 client.js）即报 failed to load —— 保留官方实体可避免该损坏。
	nm := filepath.Join(dir, "node_modules")
	entries, err := os.ReadDir(nm)
	if err != nil {
		return nil // 无 node_modules（从未装或已清）
	}
	for _, e := range entries {
		name := e.Name()
		if name == ".pnpm" {
			if err := prunePnpmNonOfficial(filepath.Join(nm, name)); err != nil {
				return err
			}
			continue
		}
		// scoped 目录（@scope）整体按 scope 判断：@deepseek-ai 保留，其它 scope 全删
		if !strings.HasPrefix(name, "@deepseek-ai") {
			target := filepath.Join(nm, name)
			log.Printf("reset: removing plugin dir %s", target)
			if err := os.RemoveAll(target); err != nil {
				return fmt.Errorf("删除 %s 失败：%w", target, err)
			}
		}
	}
	return nil
}

// prunePnpmNonOfficial 删除 .pnpm 虚拟仓库中的非官方条目：保留 @deepseek-ai+*（官方包实体，
// 顶层 @deepseek-ai/* 符号链接指向它们）与 . 开头的元数据文件；其余（用户插件与其依赖）
// 物理删除。
func prunePnpmNonOfficial(pnpmDir string) error {
	entries, err := os.ReadDir(pnpmDir)
	if err != nil {
		return nil // .pnpm 不存在/已删，无需处理
	}
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, "@deepseek-ai+") || strings.HasPrefix(name, ".") {
			continue // 官方包实体 / .modules.yaml 等元数据保留
		}
		target := filepath.Join(pnpmDir, name)
		log.Printf("reset: removing pnpm store entry %s", target)
		if err := os.RemoveAll(target); err != nil {
			return fmt.Errorf("删除 %s 失败：%w", target, err)
		}
	}
	return nil
}

// isOfficialHarnessPkg @deepseek-ai/* 为 harness 官方自带，重置时保留。
func isOfficialHarnessPkg(name string) bool {
	return strings.HasPrefix(name, "@deepseek-ai/")
}

// harnessGitTagForVersion 源码形态下把版本号还原为仓库 tag（优先 dsh-vX.Y.Z，兼容 dsh-X.Y.Z）。
func harnessGitTagForVersion(version string) (string, error) {
	candidates := []string{"dsh-v" + version, "dsh-" + version}
	for _, tag := range candidates {
		if out := runHarnessCmdCapture("git", "rev-parse", "--verify", "--quiet", tag+"^{commit}"); out != "" {
			return tag, nil
		}
	}
	return "", fmt.Errorf("harness 仓库中未找到版本 %s 对应的 tag（dsh-v%s / dsh-%s）", version, version, version)
}

// resetResult 一次重置/版本应用的结果。同步「重启生效」走静默通道（popup=nil），
// 按本结果判定成功与失败原因并反馈到进度视图与状态提示。
type resetResult struct {
	OK   bool
	Err  string // 失败原因（用户可读，已含收尾建议）
	Note string // 成功说明（含清理提示）
}

// failResetFlow 重置失败统一收尾：尽力把服务拉回可用后回报（popup 非 nil 时弹原生对话框）。
// runHarnessResetFlow 在第 0 步就 killServer 了，各失败分支若直接返回，用户会同时面对
// 「重置失败」与「服务停摆」——2026-09-10 mac 实证：重置安装失败虽已还原目录，服务却一直
// 停着（22:29:47 停 → 22:38:13 才被后续更新拉起），只能手动点重启。
func failResetFlow(splash *SplashState, msg string, popup func(string)) resetResult {
	recovered := true
	if !serverResponding(webURL) {
		recovered = restartAndVerifyServer()
	}
	if !recovered {
		msg += "\n\n服务未能自动恢复，请点击「重启服务」后重试。"
	}
	splash.Close()
	if popup != nil {
		popup(msg)
	}
	return resetResult{Err: msg}
}

// resetFlowSplash 重置流程的进度视图。常规入口（popup != nil，用户点「重置服务」）自建一个并
// 由调用方收尾；同步「重启生效」的静默通道（silent=true）若外层应用流程已有进度视图，则复用它
// ——自建会把相位打回 startup（前端从「应用同步改动」视图切到通用启动视图、取消按钮消失），
// 并会在 harness 步结束时关掉视图/隐藏窗口，而外层的插件步骤还在跑（2026-09-22 现场问题②：
// harness 同步完进度窗口自动关闭、后半程进度无处可看）。
// 返回 (进度视图, 是否由调用方负责收尾)。
func resetFlowSplash(silent bool) (*SplashState, bool) {
	return resetFlowSplashTitled(silent, T("正在重置 DeepSeek Harness…"))
}

// resetFlowSplashTitled 同 resetFlowSplash，但自建视图时用给定标题
// （desktop 形态的重置重装的是官方桌面端，进度视图标题用对应的桌面端文案，见 desktop_reset.go）。
func resetFlowSplashTitled(silent bool, title string) (*SplashState, bool) {
	if silent && splashActive.Load() {
		return &SplashState{
			Update: func(text string, pct float64) { emitSplash(text, pct) },
			Close:  func() {}, // 收尾交给外层应用流程：它才知道整批是否做完
		}, false
	}
	return startSplash(title), true
}

// runHarnessReset 重置 DeepSeek Harness（常规页「重置服务」按钮）：带原生对话框的 UI 入口。
// 实现见 runHarnessResetFlow；同步应用的「重启生效」走 popup=nil 的静默通道复用同一实现。
func runHarnessReset(clearSessions, clearPlugins bool, reqTarget string) {
	runHarnessResetFlow(clearSessions, clearPlugins, reqTarget, func(msg string) {
		showMessageBox(msg, appName)
	})
}

// runHarnessResetFlow 重置 DeepSeek Harness：停服务 →（可选）清会话/清插件 →
// 全新安装 reqTarget（前端从「重置目标版本」下拉选择的任意官方 npm 版本，含更高版本与
// 预发布；默认选中当前版本=同版本重装）→ 重启校验。reqTarget 为空或格式非法为防御性
// 失败（前端已保证传具体版本：候选与默认目标均在弹窗打开时由 GetResetVersions 一次查证，
// 这里不再触网查询）。clearSessions / clearPlugins 由前端勾选弹窗传入（版本回退始终执行，
// 必选项）。
//
// popup 为弹窗通道：nil = 静默（同步应用的「重启生效」用，进度与结果由调用方呈现），
// 非 nil = 每条结束信息交给它弹原生对话框（常规页按钮行为不变）。
//
// 重置后启动受阻时按「不回滚优先」处置：先禁用点名嫌疑用户插件，仍失败再禁用
// 全部用户插件，任一成功即保留新版本；两级都失败（核心故障）才还原备份目录。
// 异步执行（按钮触发后 go 调用）。
func runHarnessResetFlow(clearSessions, clearPlugins bool, reqTarget string, popup func(string)) resetResult {
	splash, ownSplash := resetFlowSplash(popup == nil)
	if ownSplash {
		defer splash.Close()
	}
	// 与插件操作批处理互斥（两者都会停服 + 跑 pnpm）。用 Swap 保留进入前的值：同步「重启生效」
	// 的应用流程外层早已置位，内层结束时若直接 Store(false)，后半程（插件）就失去了互斥保护。
	prevBusy := harnessOpBusy.Swap(true)
	defer harnessOpBusy.Store(prevBusy)
	prevVer := installedHarnessVersion()
	// 重置结束（含失败还原）时按「版本是否真的变了」上报操作记录（选择的目标版本即"最后选用的版本"）。
	defer reportHarnessVersionIfChanged(prevVer)

	// 0) 先停止服务（否则运行中的 node 占用文件，清空/重装会失败）
	splash.Update(T("正在停止后台服务…"), 0.1)
	killServer()
	waitPortReleased(port, portReleaseTimeout)

	// 0.5) 形态判定：npm 预构建 / 缺失 → npm 全新安装；源码 checkout → 暂不支持自动清空重装。
	if isSourceHarnessDir() {
		return failResetFlow(splash, "重置失败：当前为源码 checkout 形态，暂不支持自动清空目录重装。\n"+
			"请先在 Web UI 切换到 npm 预构建形态后再重置，或手动处理源码目录。\n\n日志："+unifiedLogPath(), popup)
	}

	// 1) 目标版本：弹窗已选（GetResetVersions 在弹窗打开时查过 npm 列表并给出默认目标）；
	//    此处只做本地格式校验，不再查询最新版本号——版本真实可装性由下方 pnpm add 决定，
	//    失败走备份还原兜底并提示。
	splash.Update(T("正在准备全新安装…"), 0.2)
	target := reqTarget
	if target == "" {
		return failResetFlow(splash, "重置失败：未选择重置目标版本，请重新打开弹窗选择后再试。\n\n日志："+unifiedLogPath(), popup)
	}
	if !validResetTarget(target) {
		return failResetFlow(splash, fmt.Sprintf("重置失败：目标版本 %q 格式非法，请重新打开弹窗选择。\n\n日志：%s",
			target, unifiedLogPath()), popup)
	}
	log.Printf("reset: clean reinstall to %s (shape=npm) clearSessions=%v clearPlugins=%v explicitTarget=%v",
		orDash(target), clearSessions, clearPlugins, true)

	// 2) 清空原目录 + 全新安装所选版本：先把旧目录整体改名为备份（快），在新目录全新安装；
	//    成功删除备份，失败还原备份（保证不留下半成品）。
	bakDir := harnessDir + ".reset-bak"
	_ = os.RemoveAll(bakDir)
	if _, serr := os.Stat(harnessDir); serr == nil {
		splash.Update(T("正在清空原 harness 目录…"), 0.35)
		if rerr := os.Rename(harnessDir, bakDir); rerr != nil {
			return failResetFlow(splash, "重置失败：无法备份原目录（"+rerr.Error()+"）。\n\n请检查文件占用后重试。\n\n日志："+unifiedLogPath(), popup)
		}
	}
	if err := os.MkdirAll(harnessDir, 0o755); err != nil {
		_ = os.Rename(bakDir, harnessDir) // 尽力还原
		return failResetFlow(splash, "重置失败：无法创建新目录（"+err.Error()+"）。\n\n日志："+unifiedLogPath(), popup)
	}
	restoreBackup := func() {
		_ = os.RemoveAll(harnessDir)
		if os.Rename(bakDir, harnessDir) != nil {
			log.Printf("reset: restore backup dir failed, leftover at %s", bakDir)
		}
	}
	splash.Update(fmt.Sprintf("正在全新安装 %s…（原目录文件已清空）", withV(target)), 0.55)
	// 整族钉版：家族包名取自被替换下来的原目录（锁文件/已装包），把整族锁到目标版本——只钉
	// 根包时 pnpm 会顺着 caret 范围选中上游半发布的新版本，随后在其缺失依赖上整次失败。
	family := harnessFamilyNames(bakDir)
	rerr := ensureNpmHarnessVersionPinned(target, family)
	if rerr != nil {
		restoreBackup()
		return failResetFlow(splash, "重置失败：全新安装未能完成，已还原原目录。\n"+rerr.Error(), popup)
	}
	// 旧目录备份保留到「重启健康校验通过」后再删除：重置后新版启动受阻（插件不兼容/核心
	// 故障）时可整体还原到重置前的可运行目录；备份在下方「校验通过 / 自愈成功 / 核心故障还原」
	// 三处收敛删除或还原。
	log.Printf("reset: clean reinstall done at %s (backup kept at %s)", harnessDir, bakDir)

	// 3) 可选清理（版本已回退成功；清理失败不阻断重启，仅记录并提示）
	cleanupNotes := ""
	if clearSessions {
		splash.Update(T("正在清除会话记录…"), 0.6)
		if err := removeSessions(); err != nil {
			log.Printf("reset: clear sessions failed: %v", err)
			cleanupNotes += "\n· 会话记录清理失败：" + err.Error()
		}
	}
	if clearPlugins {
		splash.Update(T("正在清除已安装的插件…"), 0.65)
		if _, err := removeInstalledPlugins(); err != nil {
			log.Printf("reset: clear plugins failed: %v", err)
			cleanupNotes += "\n· 已安装插件清理失败：" + err.Error()
		}
	}

	// 4) 重启并健康校验（就绪 + 启动日志无加载报错）；重置属于改版路径，用加长校验窗口——
	//    混装/接口不兼容的加载错误可能迟至启动后 45s 才刷出（0.1.5-rc.1 实测）。
	//    失败时优先不回滚（与「更新 Harness」同策略）：先禁用启动日志点名的用户插件
	//    （disableBootSuspects），仍失败再兜底禁用全部已激活用户插件（disableAllUserPlugins）
	//    换取新版可启动——任一成功即保留新版本并弹窗列出禁用清单；两级都失败（核心故障，
	//    官方包加载错误等禁用用户插件无法解决）才还原备份目录。
	splash.Update(T("正在重启服务…"), 0.9)
	if !restartAndVerifyServerAfterChange() {
		splash.Update(T("启动校验失败，正在排查不兼容插件…"), 0.92)
		var profileDirs []string
		for _, pf := range enumeratePluginProfiles() {
			profileDirs = append(profileDirs, pf.dir)
		}
		disabled, ok := disableBootSuspects(profileDirs)
		allDisabled := false
		if !ok {
			splash.Update(T("服务启动受阻，正在尝试禁用部分插件…"), 0.94)
			disabled, ok = disableAllUserPlugins(profileDirs)
			allDisabled = ok
		}
		if !ok {
			// 核心故障：还原重置前目录，不留半成品（备份此前一直保留）。还原后必须把服务拉回
			// 可用状态，否则用户同时面对「重置失败」与「服务停摆」（failResetFlow 负责收尾）。
			restoreBackup()
			return failResetFlow(splash, "重置未能完成：已尝试自动禁用不兼容插件，服务仍无法启动（核心故障），已还原重置前的版本。\n\n日志："+unifiedLogPath()+cleanupNotes, popup)
		}
		// 自愈成功：保留新版本（禁用清单可于「关于页 → 已安装插件」检查更新/重新启用）
		// 备份目录（整棵 node_modules）异步删除：本机实证同步删要 27s，而它只是收尾清理
		removeAllAsync(bakDir)
		clearAllLkg()
		splash.Close()
		names := make([]string, 0, len(disabled))
		for _, d := range disabled {
			names = append(names, d.Name)
		}
		logUI("重置服务完成（含不兼容插件自动禁用）",
			fmt.Sprintf("v%s | 禁用 %s", target, strings.Join(names, "、")))
		detail := fmt.Sprintf("DeepSeek Harness 已重置到 %s，服务已重启。\n\n以下插件与新版本不兼容，已自动禁用（保留记录，可在「关于页 → 已安装插件」中检查更新后重新启用）：\n· %s",
			withV(target), strings.Join(names, "、"))
		if allDisabled {
			detail = fmt.Sprintf("DeepSeek Harness 已重置到 %s，服务已重启。\n\n未能定位到具体的不兼容插件，已禁用全部已激活的用户插件以保证新版启动（保留记录，可在「关于页 → 已安装插件」中逐个重新启用）：\n· %s",
				withV(target), strings.Join(names, "、"))
		}
		if clearSessions {
			detail += "\n· 会话记录已清除"
		}
		if clearPlugins {
			detail += "\n· 已安装插件已清除"
		}
		if popup != nil {
			popup(detail + cleanupNotes)
		}
		refreshSyncAfterReset(clearPlugins, prevVer) // 重置后同步状态立刻按本机现状刷新
		return resetResult{OK: true, Note: detail + cleanupNotes}
	}
	// 校验通过：备份不再需要，回退后的状态即新的良好基线，旧 LKG 不应再用于回退。
	// 同自愈分支：备份异步删（同步删要几十秒），下次重置开头也会清理残留。
	removeAllAsync(bakDir)
	clearAllLkg()
	splash.Close()
	detail := T("DeepSeek Harness 已重置：\n")
	if clearSessions {
		detail += "· 会话记录已清除\n"
	}
	if clearPlugins {
		detail += "· 已安装插件已清除\n"
	}
	detail += "· 版本：已全新安装 " + withV(target) + "（原 harness 目录文件已全部清空）\n"
	detail += "服务已重启。" + cleanupNotes
	if popup != nil {
		popup(detail)
	}
	refreshSyncAfterReset(clearPlugins, prevVer) // 重置后同步状态立刻按本机现状刷新
	return resetResult{OK: true, Note: detail}
}

// ==================== 重置内容统计（弹窗勾选前展示数量） ====================

// countResetSessions 统计 ~/.dsh/sessions 下的会话数量。
// 兼容两级布局（sessions/<scope>/<session>，计 scope 下的 session 目录数）与
// 单级布局（sessions/<session>，计一级目录数）。与 removeSessions（删除整个 sessions 根）范围一致。
func countResetSessions() int {
	root := sessionsSourceDir()
	if root == "" {
		return 0
	}
	n := 0
	entries, err := os.ReadDir(root)
	if err != nil {
		return 0
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		inner, err := os.ReadDir(filepath.Join(root, e.Name()))
		if err != nil || len(inner) == 0 {
			n++
			continue
		}
		dirs := 0
		for _, ie := range inner {
			if ie.IsDir() {
				dirs++
			}
		}
		if dirs > 0 {
			n += dirs
		} else {
			n++ // 单级布局：一级目录即一个会话
		}
	}
	return n
}

// countInstalledPlugins 统计用户安装的插件数量（与 removeInstalledPlugins 清理口径一致：
// 各 profile package.json dependencies 中非 @deepseek-ai 条目总数；旧布局 profiles 根同样统计）。
func countInstalledPlugins() int {
	home := dshHomeDir()
	if home == "" {
		return 0
	}
	profilesRoot := filepath.Join(home, "profiles")
	dirs := []string{}
	if entries, err := os.ReadDir(profilesRoot); err == nil {
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			if _, err := os.Stat(filepath.Join(profilesRoot, e.Name(), "package.json")); err == nil {
				dirs = append(dirs, filepath.Join(profilesRoot, e.Name()))
			}
		}
	}
	if _, err := os.Stat(filepath.Join(profilesRoot, "package.json")); err == nil {
		dirs = append(dirs, profilesRoot)
	}
	total := 0
	for _, dir := range dirs {
		if data, err := os.ReadFile(filepath.Join(dir, "package.json")); err == nil {
			var root struct {
				Dependencies map[string]string `json:"dependencies"`
			}
			if json.Unmarshal(data, &root) == nil {
				for k := range root.Dependencies {
					if !isOfficialHarnessPkg(k) {
						total++
					}
				}
			}
		}
	}
	return total
}

// removeSessions 清除全部历史会话（删除 ~/.dsh/sessions 整个目录）。调用前须已 killServer。
func removeSessions() error {
	dir := sessionsSourceDir()
	if dir == "" {
		return nil
	}
	if _, err := os.Stat(dir); err != nil {
		return nil // 无会话目录
	}
	log.Printf("reset: removing sessions root %s", dir)
	return os.RemoveAll(dir)
}

// ==================== 重置目标版本选择（弹窗下拉） ====================

// ResetVersionOption 重置目标下拉的单个候选版本。
type ResetVersionOption struct {
	Version    string `json:"version"`
	Prerelease bool   `json:"prerelease"` // 预发布通道版本（-alpha/-beta/-rc 等），界面以警示色标注
	// LocalPath / Size 桌面端重置专用：本机已有该版本的官方安装包时给出路径与体积，选中即无需下载
	// （npm 形态恒为空，见 desktop_reset.go）。
	LocalPath string `json:"localPath,omitempty"`
	Size      int64  `json:"size,omitempty"`
	// ThirdParty 第三方构建（macOS Intel 社区自动构建）：列表项需标注，重置时从对应 release 下载。
	ThirdParty bool `json:"thirdParty,omitempty"`
}

// ResetVersionInfo GetResetVersions 返回的重置目标信息：当前版本、可选目标、默认选中与说明。
type ResetVersionInfo struct {
	Form    string               `json:"form"`    // "npm" | "source" | "desktop"（官方桌面端）
	Current string               `json:"current"` // 当前已装版本（识别失败为空）
	Options []ResetVersionOption `json:"options"` // npm 全部已发布版本 / 桌面端可选重装版本（按新→旧）
	Default string               `json:"default"` // 默认选中版本（优先当前版本=同版本重装；其次最近可用稳定版）
	Note    string               `json:"note"`    // 边界说明或错误原因（面向用户）
}

// buildResetVersionOptions 由 npm 已发布版本构建重置目标候选（任意版本均可选，不限 ≤ 当前）：
//   - 列出全部已发布版本（去重、去 dsh-/v 前缀，按新→旧排序，预发布标注）；
//   - Default = 优先当前版本（同版本重装，重置语义下最安全）；当前不在列表时取「不高于当前的
//     最近稳定版」；再取最新稳定版；全部为预发布时取最新发布；
//   - current 为空（当前版本识别失败）时列出全部版本、默认最新稳定版。
func buildResetVersionOptions(versions []string, current string) (opts []ResetVersionOption, def string) {
	seen := map[string]bool{}
	for _, v := range versions {
		v = strings.TrimPrefix(strings.TrimPrefix(v, "dsh-"), "v")
		if v == "" || seen[v] {
			continue
		}
		seen[v] = true
		opts = append(opts, ResetVersionOption{Version: v, Prerelease: !isStableVersion(v)})
	}
	sort.Slice(opts, func(i, j int) bool { return compareVersions(opts[i].Version, opts[j].Version) > 0 })
	if current != "" {
		for _, o := range opts {
			if o.Version == current {
				def = current
				break
			}
		}
	}
	if def == "" && current != "" {
		// 当前版本不在已发布列表：取「不高于当前的最近稳定版」（列表新→旧，首个命中即最近）
		for _, o := range opts {
			if !o.Prerelease && compareVersions(o.Version, current) <= 0 {
				def = o.Version
				break
			}
		}
	}
	if def == "" {
		for _, o := range opts {
			if !o.Prerelease {
				def = o.Version
				break
			}
		}
	}
	if def == "" && len(opts) > 0 {
		def = opts[0].Version // 全部为预发布：最新发布
	}
	return opts, def
}

// validResetTarget 本地校验目标版本格式（近似 npm semver；纯防御——防止异常入参进入
// pnpm add 的版本拼接，如空值/路径/参数注入）。弹窗候选本身来自 npm 已发布版本列表。
func validResetTarget(v string) bool {
	if v == "" || len(v) > 64 {
		return false
	}
	if v[0] == '.' || v[len(v)-1] == '.' {
		return false // 前导/尾随点：非合法 semver
	}
	digit, dot := false, false
	for i := 0; i < len(v); i++ {
		c := v[i]
		switch {
		case c >= '0' && c <= '9':
			digit = true
		case c == '.':
			if dot && i > 0 && v[i-1] == '.' {
				return false // 连续点：非合法 semver
			}
			dot = true
		case c == '-' || c == '+' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z'):
			// 预发布/构建后缀与字母
		default:
			return false
		}
	}
	return digit && dot
}

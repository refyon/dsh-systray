// account_sync_plugin.go：把同步来的插件变更落到本机（按 key 里的 profile 落到对应环境）。
//
// 复用既有插件链路的安全语义：停服 → 快照（package.json / pnpm-lock.yaml 复制 + node_modules 改名）
// → pnpm 操作 → 重启校验 → 失败回退；成功则提升 LKG 并清理快照。
// 与用户手动操作的区别：不经过「待应用」队列（用户点「重启生效」本就是一次显式确认）。
//
// 两个例外（见 profileNeedsServiceVerify）：
//   - desktop profile：其加载由官方桌面端自己负责，托盘无法驱动桌面端重启 → 只做文件变更；
//   - desktop 启动方式：托盘自带的 Web 服务本就不该在跑 → 同样不重启、不做启动校验。
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"
)

// webProfileDir 定位 web profile 目录。
func webProfileDir() (string, bool) {
	return pluginProfileDir(accountPluginProfile)
}

// pluginProfileDir 定位某个命名 profile 的目录（不存在返回 false）。
func pluginProfileDir(profile string) (string, bool) {
	for _, pf := range enumeratePluginProfiles() {
		if pf.label == profile {
			return pf.dir, true
		}
	}
	return "", false
}

// serviceHandlesProfile 改这个 profile 之前，是否需要先停掉托盘管理的后台服务。
//
// 与 profileNeedsServiceVerify 同一判据（同一环境），但用途不同：停服只对「服务自己加载的那个
// profile」成立。desktop profile 的 node_modules 不在服务加载路径上、锁不了服务的文件，停服纯属
// 副作用——而它的变更按设计不做重启校验，服务被停掉就再也没人拉起来（2026-10-09 现场：同步
// 三个 desktop 插件时把 18080 的服务杀掉，用户只看到「跳过重启校验」，服务一直没起，直到手动
// 点「重启后台服务」）。
func serviceHandlesProfile(profile string) bool {
	return profileNeedsServiceVerify(profile)
}

// pluginProfileAvailable 本机是否存在该 profile 环境（口径同 enumeratePluginProfiles：目录下有
// package.json）。
//
// 默认 profile（web）恒为可用：它由托盘自带的 Web 服务维护，目录缺失（手工删掉 ~/.dsh）时正是靠
// 同步把插件恢复回来，判成「不适用」会让待生效项被静默丢弃（见 accountReenqueueDriftedApplied）。
// 其余命名 profile（desktop = 官方桌面端环境）由对应客户端拥有：本机没有这个环境时，账号里该环境
// 的插件记录**不适用本机**——既不进待生效集合，也不该以「未找到 desktop profile 目录」长期占住
// 「重启生效」提示（2026-10-09 现场：卸载官方桌面端后，3 项 desktop 插件同步恒报应用失败）。
// 之后环境出现时（例如重新装了桌面端），漂移重判会把记录重新入队（见 accountReenqueueDriftedApplied）。
func pluginProfileAvailable(profile string) bool {
	profile = strings.TrimSpace(profile)
	if profile == "" || profile == accountPluginProfile {
		return true
	}
	_, ok := pluginProfileDir(profile)
	return ok
}

// accountProfileSkipLogged 本机缺少某环境的「跳过同步记录」日志已记过的 key（按 key 节流：每进程
// 一次——判定在每轮同步与启动重校验里都会跑，不节流会把日志刷满）。
var (
	accountProfileSkipMu     sync.Mutex
	accountProfileSkipLogged = map[string]bool{}
)

// logPluginProfileSkipped 记录一次「本机没有该环境，跳过其插件同步记录」（同一 key 只记一次）。
func logPluginProfileSkipped(key, profile string) {
	accountProfileSkipMu.Lock()
	seen := accountProfileSkipLogged[key]
	accountProfileSkipLogged[key] = true
	accountProfileSkipMu.Unlock()
	if seen {
		return
	}
	logInfo("account", "本机没有 %s 环境，跳过该环境的插件同步记录（%s）；该环境出现后会自动重新纳入同步",
		profile, key)
}

// profileNeedsServiceVerify 该 profile 的插件变更是否需要「重启后台服务并做启动校验」。
//
//   - desktop 启动方式：托盘自带的 Web 服务不在运行（其引擎属于官方桌面端），无从校验；
//   - desktop profile：插件由官方桌面端加载，托盘无法重启它，变更在桌面端重启后生效；
//   - 其余（web profile + web 启动方式）：保持原有的停服/重启/校验/自愈语义。
func profileNeedsServiceVerify(profile string) bool {
	if launchTargetIsDesktop() {
		return false
	}
	return profile == accountPluginProfile
}

// pluginDepArg 构造 pnpm 依赖参数：
// 带协议前缀的 spec（github:/git+/http(s)/file:/npm:）与 GitHub owner/repo 简写原样使用，
// 其余（版本范围、固定版本）拼成 name@spec。
func pluginDepArg(name, spec string) string {
	s := strings.TrimSpace(spec)
	if s == "" {
		return name
	}
	// 账号记录可能带着另一台机器的自建中转地址（<base>/p/<owner>/<repo>/tar.gz/<sha>）：
	// 该地址只对配置了同一 mirrorBase 的机器可用，直接用会因缺少该 host 凭据而 401，
	// 还原成 GitHub 原点后由本机 git 凭据安装。
	if alt, ok := mirrorOriginArg(s); ok && !mirrorTarballFromLocal(s) {
		logInfo("account", "插件 %s：账号记录里的中转地址不属于本机，改从 GitHub 原点安装", name)
		return alt
	}
	// 自建中转 Worker 启用时：github: spec 改写为固定 commit 的中转 tarball 地址
	//（解析失败则原样回退，不影响安装）。
	if mirrorBase != "" {
		if u, err := mirrorTarballSpec(s); err == nil && u != "" {
			return u
		}
	}
	if specGitHubShorthandRe.MatchString(s) {
		return s
	}
	lower := strings.ToLower(s)
	for _, prefix := range []string{"github:", "git+", "http://", "https://", "file:", "link:", "workspace:", "npm:"} {
		if strings.HasPrefix(lower, prefix) {
			return s
		}
	}
	return name + "@" + s
}

// applyPluginOp 应用一条插件变更到 key 指定的 profile（install/update → 安装到目标版本；remove → 卸载）。
func applyPluginOp(profile, name string, v pluginOpValue) error {
	dir, ok := pluginProfileDir(profile)
	if !ok {
		return fmt.Errorf("未找到 %s profile 目录，无法同步插件 %s", profile, name)
	}
	if v.Action == "remove" {
		return removePluginFromProfile(dir, profile, name)
	}
	spec, exact, skip := pluginApplySpec(dir, name, v)
	if skip {
		return nil // 版本维度已达标、记录 spec 又自相矛盾：本次无需改动（原因见 pluginApplySpec）
	}
	if spec == "" {
		return fmt.Errorf("插件 %s 缺少 spec/version，无法安装", name)
	}
	// GitHub 来源 + 已有凭据：幂等补齐 git 凭据助手与 npmrc tokenHelper（与插件批处理路径
	// 同口径，见 plugin_batch.go：563）——缺失时私有仓库必然解析失败。未授权过的机器不会
	// 在此触发授权流程（ghAuthToken 为空则跳过）。
	if source, _, _ := classifyPluginSpec(spec); source == "github" && ghAuthToken() != "" {
		ensureGitHubPrivateRepoCreds()
	}
	dep := pluginDepArg(name, spec)
	if err := installPluginIntoProfile(dir, profile, name, dep); err != nil {
		return err
	}
	if exact != "" {
		return verifyInstalledTargetVersion(dir, name, exact)
	}
	if pin := pinnedGitCommitOf(spec); pin != "" && gitDepVerifiable(dep) {
		return verifyInstalledGitRef(dir, name, pin)
	}
	return nil
}

// gitDepVerifiable 该依赖参数是按 git 装的、能查到解析到的 commit。
// 中转 tarball 地址（<host>/p/<owner>/<repo>/tar.gz/<sha>）装出来的 lockfile 条目里没有 commit，
// 校验不了就不校验（不能因为「查不到」把本来装成功的变更回退掉）。
func gitDepVerifiable(dep string) bool {
	return !mirrorTarballURLRe.MatchString(strings.TrimSpace(dep))
}

// pluginPendingTarget 一条待应用的插件同步记录（值已解析；Raw 用于回写基线）。
type pluginPendingTarget struct {
	Key   string
	Name  string
	Value pluginOpValue
	Raw   json.RawMessage
}

// applyPluginGroupWithRetry 把同一环境的多条插件变更合并成一次安装（一次停服/重启）。
//
// 逐条安装会把「一条插件变更 = 两个 profile 键」放大成几十秒内反复重启服务
// （2026-12-08 现场：5 项同步改动 → 5 次停服重启）；合并后每个环境只停一次、只校验一次。
// 网络瞬断按 applyRetryDelays 退避重试，非网络原因（版本不存在、入口预检失败）直接失败。
func applyPluginGroupWithRetry(ctx context.Context, profile string, items []pluginPendingTarget, notify func(string, float64), pct float64) error {
	dir, ok := pluginProfileDir(profile)
	if !ok {
		return fmt.Errorf("未找到 %s profile 目录，无法同步插件", profile)
	}
	var targets []pluginInstallTarget
	for _, it := range items {
		spec, exact, skip := pluginApplySpec(dir, it.Name, it.Value)
		if skip {
			continue // 版本维度已达标、记录 spec 又自相矛盾：本次无需改动（见 pluginApplySpec）
		}
		if spec == "" {
			return fmt.Errorf("插件 %s 缺少 spec/version，无法安装", it.Name)
		}
		if source, _, _ := classifyPluginSpec(spec); source == "github" && ghAuthToken() != "" {
			ensureGitHubPrivateRepoCreds()
		}
		targets = append(targets, pluginInstallTarget{
			Name: it.Name, Dep: pluginDepArg(it.Name, spec), Exact: exact, Commit: pinnedGitCommitOf(spec),
		})
	}
	if len(targets) == 0 {
		logInfo("account", "同步的插件变更本机已满足，跳过安装：%s（%s）", pluginPendingNames(items), profile)
		return nil
	}
	var lastErr error
	for i, wait := range applyRetryDelays {
		if wait > 0 {
			notify(fmt.Sprintf(T("网络异常，%d 秒后重试（第 %d 次）…"), int(wait.Seconds()), i+1), pct)
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(wait):
			}
		}
		err := installPluginsIntoProfileBatch(dir, profile, targets)
		if err == nil {
			return nil
		}
		lastErr = err
		if !isTransientNetworkError(err) {
			return err
		}
		logWarn("account", "插件批量安装网络异常，准备重试: %v", err)
	}
	return lastErr
}

// pluginPendingNames 待应用插件名的顿号串（日志/进度文案）。
func pluginPendingNames(items []pluginPendingTarget) string {
	names := make([]string, 0, len(items))
	for _, it := range items {
		names = append(names, it.Name)
	}
	return strings.Join(names, "、")
}

// pluginGroupLabel 一组插件变更的界面名（与 accountApplyLabel 同口径标注环境）。
func pluginGroupLabel(profile string, items []pluginPendingTarget) string {
	if profile == accountPluginProfile {
		return T("插件") + " " + pluginPendingNames(items)
	}
	return T("插件") + " " + pluginPendingNames(items) + "（" + profile + "）"
}

// pluginApplySpec 本次应用要安装的依赖 spec；exact 非空表示走了「按精确目标版本安装」；
// skip=true 表示本次不做任何安装动作（版本维度已达标，且记录的 spec 与它自己的 Version 矛盾）。
//
// 为什么不能直接用账号里的 spec：跨机的 spec 常是范围（如 ^1.7.35），而 `pnpm add <name>@<范围>`
// 在锁定文件里的版本已满足该范围时**不升级**（pnpm 11 实测：先装 1.7.35，再 add ^1.7.35 仍是
// 1.7.35，且连 package.json 的 spec 都不改写）。于是另一台机器升到 1.7.40 后，本机反复点
// 「重启生效」仍是 1.7.35，却报应用成功——30 秒后漂移重判又把它放回待生效，表现为「一直提示
// 1 项待同步」（2026-09-28 现场）。目标版本比本机已装的**新**时按精确版本安装才能真正追平；
// 目标更旧时不改判（本机更新的情况由补报路径上报账号，这里不能把新版本降级）。
//
// skip 的由来（2026-09-30 现场）：账号记录 spec=1.7.44 / version=1.7.45（老客户端把升级前的
// spec 写进了记录）。本机已是 1.7.45 时，版本维度无需变更，照搬 spec 反而 `pnpm add name@1.7.44`
// 把版本装回 1.7.44——记录自相矛盾时以 Version 为准，本次不动。
func pluginApplySpec(dir, name string, v pluginOpValue) (spec, exact string, skip bool) {
	spec = strings.TrimSpace(v.Spec)
	target := strings.TrimSpace(v.Version)
	if v.Source == "npm" && target != "" {
		cur := installedPluginVersion(dir, name)
		if !versionTargetSatisfied(cur, target) && compareVersions(target, cur) > 0 {
			return target, target, false
		}
		if versionTargetSatisfied(cur, target) && pluginRecordSpecStale(v) {
			logInfo("account", "插件 %s 的账号记录自相矛盾（spec=%s / version=%s），本机 %s 已满足目标版本：本次不改动",
				name, spec, target, cur)
			return "", "", true
		}
	}
	if spec == "" {
		spec = target
	}
	return spec, "", false
}

// verifyInstalledTargetVersion 精确安装后的校验：本机版本必须达到账号目标，否则如实报错。
// 宁可让这次「重启生效」以失败收场并给出原因，也不要静默成功、把同一项无限交回待生效。
func verifyInstalledTargetVersion(dir, name, target string) error {
	got := installedPluginVersion(dir, name)
	if versionTargetSatisfied(got, target) {
		return nil
	}
	return fmt.Errorf("插件 %s 安装后版本为 %s，未达到账号目标 %s", name, orDash(got), target)
}

// verifyInstalledGitRef 固定 commit 记录的装后校验：本机解析到的 commit 必须就是记录里的那个。
// 查不到解析结果（lockfile 缺失等）按失败处理——无法确认就等于没装到目标。
func verifyInstalledGitRef(dir, pkgName, want string) error {
	_, got := pluginInstalledGitRef(dir, pkgName)
	if got == "" {
		return fmt.Errorf("插件 %s 的 git 解析结果缺失，无法确认是否装到目标 commit %s", pkgName, want)
	}
	if strings.HasPrefix(got, want) || strings.HasPrefix(want, got) {
		return nil
	}
	return fmt.Errorf("插件 %s 安装后 commit 为 %s，未达到账号目标 %s", pkgName, got, want)
}

// stopServiceForProfileChange 改 profile 前的停服动作（测试可替换，见 installPluginIntoProfile）。
var stopServiceForProfileChange = func() { killServer() }

// restartServiceAfterProfileChange 失败回退后的重启动作（与 serverVerify 同一实现，单测可替换）。
var restartServiceAfterProfileChange = func() { restartAndVerifyServer() }

// installPluginIntoProfile 安装依赖到 profile：快照 → pnpm add → 登记激活清单 → 入口预检 →
// 重启校验 → 失败回退。
//
// 必须同时登记 dsh.profile.bundles：harness 只加载激活清单里的插件，而 pnpm add 只写
// dependencies——只装不登记就会出现「关于页插件齐全、harness 会话设置→插件里找不到」
// （2026-09-21 现场问题；用户靠手动导入备份才恢复，导入路径正是会合并 bundles 的那条）。
//
// handlesService=false（desktop profile / desktop 启动方式）时不重启服务、不做启动校验，也不提升
// LKG——没有校验过就不能把当前状态当成新基线（见 profileNeedsServiceVerify）；同样也不能停服务：
// 停了不会再有人拉起（见 serviceHandlesProfile）。
func installPluginIntoProfile(dir, profile, name, dep string) error {
	handlesService := serviceHandlesProfile(profile)
	if handlesService {
		stopServiceForProfileChange() // 运行中的 node 占用文件，快照改名会失败（服务未运行时为 no-op）
	}
	// 台账判据：安装前该包是否已在——只有「从无到有」才算新的安装事件（版本更新不刷新安装
	// 时刻，与删除墓碑判定依赖的「重新安装」语义一致，见 plugin_install_times.go）。
	wasInstalled := installedPluginVersion(dir, name) != ""
	hadNM := snapshotPluginProfile(dir)
	rollback := func(reason string) error {
		restorePluginProfileSnapshot(dir, hadNM)
		if handlesService {
			restartServiceAfterProfileChange()
		}
		return errors.New(reason)
	}
	if err := runProfileCmd(dir, pnpmCmd(), "add", dep); err != nil {
		// 中转地址不可用（401/网络）时回到 GitHub 原点再试一次：中转只是加速通道，
		// 失败不应让本机永远清不掉这条同步记录。
		if alt, ok := mirrorOriginArg(dep); ok {
			logWarn("account", "插件 %s 经中转地址安装失败，回退 GitHub 原点重试：%v", name, err)
			if rerr := runProfileCmd(dir, pnpmCmd(), "add", alt); rerr == nil {
				err = nil
			} else {
				err = fmt.Errorf("%v；回退 GitHub 原点仍失败：%v", err, rerr)
			}
		}
		if err != nil {
			return rollback(fmt.Sprintf("安装 %s 失败：%v", dep, err))
		}
	}
	if err := activateSyncedPlugin(dir, name); err != nil {
		return rollback(fmt.Sprintf("%s %v，已回退", name, err))
	}
	if !handlesService {
		log.Printf("[sync] %s：跳过重启校验（该环境的加载由用户侧客户端负责），改动重启后生效", profile)
		cleanupPluginProfileSnapshot(dir)
		notePluginInstalled(profile, name, wasInstalled)
		return nil
	}
	if ok, why := serverVerifyReason(); !ok {
		return rollback(fmt.Sprintf("更新后服务未能通过启动校验，已回退：%s", why))
	}
	promoteProfileLkg(dir)
	cleanupPluginProfileSnapshot(dir)
	notePluginInstalled(profile, name, wasInstalled)
	return nil
}

// pluginInstallTarget 批量安装里的一条目标：依赖参数已由 pluginApplySpec 解析好。
type pluginInstallTarget struct {
	Name   string
	Dep    string
	Exact  string // npm 精确版本，非空则装后校验
	Commit string // git 固定 commit，非空则装后校验
}

// installPluginsIntoProfileBatch 一次 pnpm add 装多个插件、一次停服/重启校验，任一步失败整体回退。
//
// 安全语义与 installPluginIntoProfile 相同（快照 → pnpm → 登记激活 + 入口预检 → 装后校验 →
// 启动校验 → 失败回退 / 成功提升 LKG），区别只是把同一环境的多条变更合并成一次 pnpm 与一次重启：
// 逐条装会把「一条插件变更 = 两个 profile 键」放大成几十秒内反复重启服务
// （2026-12-08 现场：5 项同步改动 → 5 次停服重启）。
func installPluginsIntoProfileBatch(dir, profile string, targets []pluginInstallTarget) error {
	if len(targets) == 0 {
		return nil
	}
	handlesService := serviceHandlesProfile(profile)
	if handlesService {
		stopServiceForProfileChange()
	}
	wasInstalled := make(map[string]bool, len(targets))
	for _, t := range targets {
		wasInstalled[t.Name] = installedPluginVersion(dir, t.Name) != ""
	}
	hadNM := snapshotPluginProfile(dir)
	rollback := func(reason string) error {
		restorePluginProfileSnapshot(dir, hadNM)
		if handlesService {
			restartServiceAfterProfileChange()
		}
		return errors.New(reason)
	}

	deps := make([]string, 0, len(targets))
	for _, t := range targets {
		deps = append(deps, t.Dep)
	}
	names := pluginTargetNames(targets)
	if err := runProfileCmd(dir, pnpmCmd(), append([]string{"add"}, deps...)...); err != nil {
		// 中转地址不可用（401/网络）时回到 GitHub 原点整批重试一次：中转只是加速通道。
		if alts, ok := mirrorOriginDeps(deps); ok {
			logWarn("account", "插件 %s 经中转地址安装失败，回退 GitHub 原点重试：%v", names, err)
			if rerr := runProfileCmd(dir, pnpmCmd(), append([]string{"add"}, alts...)...); rerr == nil {
				err = nil
			} else {
				err = fmt.Errorf("%v；回退 GitHub 原点仍失败：%v", err, rerr)
			}
		}
		if err != nil {
			return rollback(fmt.Sprintf("安装 %s 失败：%v", names, err))
		}
	}
	for _, t := range targets {
		if err := activateSyncedPlugin(dir, t.Name); err != nil {
			return rollback(fmt.Sprintf("%s %v，已回退", t.Name, err))
		}
	}
	for _, t := range targets {
		if t.Exact != "" {
			if err := verifyInstalledTargetVersion(dir, t.Name, t.Exact); err != nil {
				return rollback(err.Error())
			}
		}
		if t.Commit != "" && gitDepVerifiable(t.Dep) {
			if err := verifyInstalledGitRef(dir, t.Name, t.Commit); err != nil {
				return rollback(err.Error())
			}
		}
	}
	if !handlesService {
		log.Printf("[sync] %s：跳过重启校验（该环境的加载由用户侧客户端负责），改动重启后生效", profile)
		cleanupPluginProfileSnapshot(dir)
		for _, t := range targets {
			notePluginInstalled(profile, t.Name, wasInstalled[t.Name])
		}
		return nil
	}
	if ok, why := serverVerifyReason(); !ok {
		return rollback(fmt.Sprintf("更新后服务未能通过启动校验，已回退：%s", why))
	}
	promoteProfileLkg(dir)
	cleanupPluginProfileSnapshot(dir)
	for _, t := range targets {
		notePluginInstalled(profile, t.Name, wasInstalled[t.Name])
	}
	return nil
}

// mirrorOriginDeps 把中转 tarball 依赖逐条还原成 GitHub 原点（其它形态原样保留）。
func mirrorOriginDeps(deps []string) ([]string, bool) {
	out := make([]string, 0, len(deps))
	found := false
	for _, d := range deps {
		if alt, ok := mirrorOriginArg(d); ok {
			out = append(out, alt)
			found = true
			continue
		}
		out = append(out, d)
	}
	return out, found
}

// pluginTargetNames 批量安装目标的展示名（日志与失败文案用）。
func pluginTargetNames(targets []pluginInstallTarget) string {
	names := make([]string, 0, len(targets))
	for _, t := range targets {
		names = append(names, t.Name)
	}
	return strings.Join(names, "、")
}

// notePluginInstalled 安装成功后的台账登记：只有「包此前不在」才算新的安装事件
// （版本更新不刷新已有记录——删除墓碑的「本机是否装得更晚」判定依赖这条语义）。
func notePluginInstalled(profile, name string, wasInstalled bool) {
	if wasInstalled {
		return
	}
	pluginInstallTimeNoteInstalled(profile, name, pluginInstallTimeNow())
}

// activateSyncedPlugin 安装成功后的落地登记：写进 dsh.profile.bundles（harness 只加载激活
// 清单里的插件，pnpm add 不写它）+ 入口预检。任一步失败由调用方回退快照。
func activateSyncedPlugin(dir, name string) error {
	if err := enablePluginInProfile(dir, name); err != nil {
		return fmt.Errorf("登记激活清单失败：%v", err)
	}
	return verifySyncedPluginLoadable(dir, name)
}

// pluginImportCheckFn 插件入口预检（测试可替换，避免单测依赖真实 node/profile 环境）。
var pluginImportCheckFn = pluginImportCheck

// verifySyncedPluginLoadable 同步安装后的确定性验收：插件入口能被 node 解析并 import
// （与导入流程的预检同一实现）。「解析类」错误不算失败：宿主包由 harness 运行时从自己的
// 依赖树提供、不在 profile 树，预检环境必然报错而运行时正常（见 preflightResolveErrorRe）。
func verifySyncedPluginLoadable(dir, name string) error {
	kind, reason := pluginImportCheckFn(dir, name)
	switch kind {
	case "", "no-apply", "no-result":
		if kind == "no-result" {
			logWarn("account", "插件入口预检未能执行（跳过验收）：%s", name)
		}
		return nil
	case "resolve-error":
		if preflightDeferMissingDep(name, reason) {
			return nil
		}
		return fmt.Errorf("入口解析失败：%s", reason)
	default:
		return fmt.Errorf("入口加载失败：%s", reason)
	}
}

// removePluginFromProfile 从 profile 卸载插件：快照 → pnpm remove → 摘除激活声明 →
// 重启校验 → 失败回退（handlesService=false 时只做文件变更、也不停服，
// 见 profileNeedsServiceVerify 与 serviceHandlesProfile）。
func removePluginFromProfile(dir, profile, name string) error {
	handlesService := serviceHandlesProfile(profile)
	if handlesService {
		stopServiceForProfileChange()
	}
	hadNM := snapshotPluginProfile(dir)
	rollback := func(reason string) error {
		restorePluginProfileSnapshot(dir, hadNM)
		if handlesService {
			restartServiceAfterProfileChange()
		}
		return errors.New(reason)
	}
	if err := runProfileCmd(dir, pnpmCmd(), "remove", name); err != nil {
		return rollback(fmt.Sprintf("卸载 %s 失败：%v", name, err))
	}
	// pnpm remove 不感知 dsh.profile.bundles：残留激活声明会让服务启动报
	// 「cannot resolve profile bundle」硬失败（与插件批处理路径同口径）。
	if err := stripProfileBundleEntry(dir, name); err != nil {
		return rollback(fmt.Sprintf("摘除 %s 激活清单失败：%v", name, err))
	}
	_ = clearProfileDisabledRecord(dir, name)
	if !handlesService {
		log.Printf("[sync] %s：跳过卸载后的启动校验（该环境的加载由用户侧客户端负责），重启后生效", profile)
		clearLkgInDir(dir) // 删除不会让启动变坏；旧基线与新状态不一致，直接清掉
		cleanupPluginProfileSnapshot(dir)
		pluginInstallTimeForget(profile, name)
		return nil
	}
	if ok, why := serverVerifyReason(); !ok {
		return rollback("卸载后服务未能通过启动校验，已回退：" + why)
	}
	clearLkgInDir(dir)
	cleanupPluginProfileSnapshot(dir)
	pluginInstallTimeForget(profile, name)
	return nil
}

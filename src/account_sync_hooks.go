// account_sync_hooks.go：把用户可见的设置 / 在线插件变更登记为操作记录（op）并立即尝试上报。
//
// 冻结决策（见 Docs/dsh-systray-connect-sync-plan.md）：
//   - 只同步 web profile 的**在线**插件（npm/github/tarball 等）；file/local 来源的本地插件不上报；
//   - 安装位置由本机派生，绝对路径一律不上报（只报 spec/source/version）；
//   - 「仅改本地记录」类变更（待重指定、自动禁用记录清理）不算插件变动，不上报；
//   - 上报是异步的：登记入队后立刻尝试一次，失败留在队列里由后台重试（状态页显示「同步失败」）。
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// profileDepSpecInDirs 读取这些 profile 目录里该包**当前**的依赖声明（第一个读到的非空声明）。
// 用于上报「操作后」的 spec（见 reportPluginBatchChanges）。
func profileDepSpecInDirs(dirs []string, name string) string {
	for _, dir := range dirs {
		data, err := os.ReadFile(filepath.Join(dir, "package.json"))
		if err != nil {
			continue
		}
		var m struct {
			Dependencies map[string]string `json:"dependencies"`
		}
		if json.Unmarshal(data, &m) != nil {
			continue
		}
		if s := strings.TrimSpace(m.Dependencies[name]); s != "" {
			return s
		}
	}
	return ""
}

// pluginOpValue 插件操作记录的 value 形状（与服务端约定一致）。
type pluginOpValue struct {
	Action  string `json:"action"` // update | remove（install 由服务端/其它客户端产生）
	Spec    string `json:"spec"`
	Source  string `json:"source"`
	Version string `json:"version"`
}

// isOnlinePluginSource 是否为在线来源（本地插件不上报）。
func isOnlinePluginSource(source string) bool {
	switch strings.ToLower(strings.TrimSpace(source)) {
	case "", "file", "local":
		return false
	default:
		return true
	}
}

// portablePluginSpec 账号记录只存跨机可用的依赖声明：本机自建中转的 tarball 地址
// 还原成 github:owner/repo——它只对配置了同一 mirrorBase 的机器可用。
func portablePluginSpec(spec string) string {
	s := strings.TrimSpace(spec)
	if alt, ok := mirrorOriginArg(s); ok {
		return alt
	}
	return s
}

// pinnedPluginSpec 把 git 来源的依赖声明锁到本机已解析的 commit（github:owner/repo#<sha>）。
//
// 为什么必须锁：`pnpm add <repo>` 装的是 HEAD，而记录只写仓库 URL 时，两台机器、两个时间点装出来
// 的内容不同；记录里的 version 只是装机那一刻的包版本，应用时照装 HEAD 根本达不到它——「应用成功」
// 之后本机与记录仍不一致，下一轮同步又把它回写成新记录，对别的设备就是一次全新的远端更新
// （2026-12-08 现场：web 装 2.1.1、记录仍 1.5.1；21 分钟内 7 次安装、5 次停服重启）。
// 锁 commit 后记录是幂等的：装的就是那个 commit，多设备最终必然一致。
func pinnedPluginSpec(dir, pkgName, spec string) (string, bool) {
	if source, _, _ := classifyPluginSpec(spec); source != "github" {
		return "", false
	}
	repo, commit := pluginInstalledGitRef(dir, pkgName)
	if repo == "" || commit == "" {
		return "", false
	}
	return "github:" + repo + "#" + commit, true
}

// pinnedGitCommitOf 记录里固定下来的 commit（github:owner/repo#<sha> 或 …repo.git#<sha>），无则空。
func pinnedGitCommitOf(spec string) string {
	_, pin := splitGitPinSpec(spec)
	return pin
}

// accountSyncKick 触发一次异步上报：不阻塞调用方；失败只记录状态，由后台重试。
func accountSyncKick() {
	accountMu.Lock()
	loggedIn := accountCur.loggedIn(time.Now())
	accountMu.Unlock()
	if !loggedIn {
		return
	}
	accountSyncWG.Add(1) // 必须在 go 之前 Add：否则测试里 Wait 可能先于计数器自增返回
	go func() {
		defer accountSyncWG.Done()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if _, err := accountFlushOps(ctx, newAccountClient("")); err != nil {
			accountSetSyncError(accountErrorText(err))
			return
		}
		accountClearSyncError()
	}()
}

// reportSettingAutostart 上报开机自启动开关：值取后端**实际注册状态**（登记失败时不会上报错值）。
func reportSettingAutostart() {
	if !accountLoggedIn() {
		return
	}
	if err := accountEnqueueOp(opKeyAutostart, isAutostartEnabled()); err != nil {
		return
	}
	accountSyncKick()
}

// reportSettingPrerelease 上报 Harness 预发布通道开关。
func reportSettingPrerelease(on bool) {
	if !accountLoggedIn() {
		return
	}
	if err := accountEnqueueOp(opKeyHarnessPrerelease, on); err != nil {
		return
	}
	accountSyncKick()
}

// reportHarnessVersionIfChanged 上报最后选用的 Harness 版本。
//
// 在「更新 / 重置 Harness」流程结束时调用：与流程开始前的版本比较，只有真的变了才上报——
// 这样不必在长流程里找成功点，失败回滚时版本未变，自然不会产生错误记录。
func reportHarnessVersionIfChanged(prev string) {
	cur := normalizeVersionText(installedHarnessVersion())
	if cur == "" || cur == normalizeVersionText(prev) {
		return
	}
	if !accountLoggedIn() {
		return
	}
	if err := accountEnqueueOp(opKeyHarnessVersion, cur); err != nil {
		return
	}
	accountRememberHarnessVersion(cur)
	accountSyncKick()
}

// accountRememberHarnessVersion 记录「本机版本已与服务端对账」（落盘，避免重复扫描/上报）。
func accountRememberHarnessVersion(v string) {
	accountMu.Lock()
	accountCur.LastReportedHarnessVersion = normalizeVersionText(v)
	_ = saveAccountState(accountCur)
	accountMu.Unlock()
}

// accountReconcileHarnessVersion 对账本机 Harness 版本并补齐服务器缺失的记录。
//
// 覆盖两种「版本不上报」的盲区（2026-09-21 评估问题②）：
//   - 服务器上没有该 key 的记录（含首次基线时 harness 仍在安装、版本读不到）；
//   - 版本在 dsh-systray 之外被**升高**（源码 checkout 切换、外部 npm 安装）。
//
// 不覆盖的情况：本机从未对账过，而服务器已有该 key 的记录——此时按 LWW 与「待生效」
// 流程收敛（避免两台机器启动时互相把版本推回去）。
//
// 版本**下降**同样不补报（2026-09-22 现场问题②）：手工删除 .dsh / harness 目录后由
// bootstrap 装回默认版本属意外回退，上报会以更大 seq 覆盖账号上的「最后选用版本」，
// 使同步永远回不到原版本；差异留给拉取阶段进入待生效，由用户点「重启生效」恢复。
func accountReconcileHarnessVersion(ctx context.Context, client *accountClient) {
	cur := normalizeVersionText(installedHarnessVersion())
	if cur == "" || !accountLoggedIn() {
		return
	}
	accountMu.Lock()
	prev := normalizeVersionText(accountCur.LastReportedHarnessVersion)
	accountMu.Unlock()
	if prev == cur {
		return // 已对账且无变化
	}
	has, err := accountServerHasKey(ctx, client, opKeyHarnessVersion)
	if err != nil {
		return // 网络/服务端问题：留给下次同步
	}
	if has && prev == "" {
		accountRememberHarnessVersion(cur) // 服务器已有记录：只记「已对账」，不覆盖他人选择
		return
	}
	if has && prev != "" && compareVersions(cur, prev) < 0 {
		// 意外回退（非托盘内重置）：只记对账、不上报，避免覆盖账号版本
		accountRememberHarnessVersion(cur)
		logInfo("account", "本机 Harness 版本低于账号记录（%s < %s）：按意外回退处理，不覆盖账号版本", cur, prev)
		return
	}
	if err := accountEnqueueOp(opKeyHarnessVersion, cur); err != nil {
		return
	}
	accountRememberHarnessVersion(cur)
	accountSyncKick()
	if has {
		logInfo("account", "本机 Harness 版本已在 dsh-systray 之外升高，已补报：%s", cur)
	} else {
		logInfo("account", "服务器缺少本机 Harness 版本记录，已补报：%s", cur)
	}
}

// ---------- 本地插件对账（托盘外安装的插件补报） ----------

// accountLocalPlugin 本机一个参与同步的在线插件（对账用快照）。
type accountLocalPlugin struct {
	Profile     string // 所属 profile（web / desktop）：同名插件在不同环境是两条独立记录
	Name        string
	Spec        string
	Source      string
	Version     string
	InstalledAt int64 // 安装时间（Unix 秒）；0 = 读不到
}

// accountServerOpHead 服务器上某个 key 的最新一条记录（seq 最大者）。
type accountServerOpHead struct {
	Seq       int64
	UpdatedAt int64 // 服务器接收时间（Unix 秒）
	Value     pluginOpValue
}

// accountFetchOpHeads 全量扫描服务器记录（自游标 0），取每个同步范围内的 key 的最新一条。
//
// 为什么不按本地游标增量扫描：判断「记录是不是已被删除」需要看**历史**记录——游标早已推过
// 那些 seq，增量扫描看不到它们，会把「另一台机器删除后本机又装回」误判成「服务器上没有记录」。
func accountFetchOpHeads(ctx context.Context, client *accountClient) (map[string]accountServerOpHead, error) {
	accountMu.Lock()
	token := accountCur.Token
	accountMu.Unlock()
	if token == "" {
		return nil, &accountError{Code: accErrUnauthorized, Message: "未登录"}
	}
	heads := map[string]accountServerOpHead{}
	cursor := int64(0)
	for i := 0; i < accountOpsScanMaxPages; i++ {
		page, err := client.OpsSince(ctx, token, cursor, accountOpsPageSize)
		if err != nil {
			return nil, err
		}
		for _, op := range page.Ops {
			if !accountSyncKeySupported(op.Key) {
				continue
			}
			if prev, ok := heads[op.Key]; ok && prev.Seq >= op.Seq {
				continue
			}
			var v pluginOpValue
			_ = json.Unmarshal(op.Value, &v) // 形态异常的值保留零值：只按 seq/时间比较
			heads[op.Key] = accountServerOpHead{Seq: op.Seq, UpdatedAt: op.UpdatedAt, Value: v}
		}
		if !page.HasMore || page.Cursor <= cursor {
			break
		}
		cursor = page.Cursor
	}
	return heads, nil
}

// accountLocalPluginInstallTime 插件包的安装时间（Unix 秒）；读不到返回 0。
//
// 取「包的创建时间」：它是 pnpm/npm 把包装进 node_modules 的时刻，正是用户在本机装它的时间；
// 更新（覆盖已有包）不改变创建时间，因此「装完又被账号上的删除记录覆盖」这一判定不会把
// 正常的版本更新误伤成「本机装得更早」。平台不支持创建时间（Unix 返回零值）时退回修改时间；
// 包目录已不在（残留声明等）时退回其所在目录的时间，仍读不到按 0 处理（当无记录补报）。
func accountLocalPluginInstallTime(dirs []string, name string) int64 {
	for _, dir := range dirs {
		p := filepath.Join(dir, "node_modules", filepath.FromSlash(name))
		st, err := os.Stat(p)
		if err != nil {
			parent := filepath.Dir(p) // scoped 包（@scope/name）落在 @scope 目录下
			if ps, perr := os.Stat(parent); perr == nil && ps.IsDir() {
				st = ps
			} else {
				continue
			}
		}
		if bt := creationTimeOf(st); bt > 0 {
			return bt
		}
		return st.ModTime().Unix()
	}
	return 0
}

// accountLocalPluginInstallTimeFor 按 profile + 插件名查本机安装时间（口径与
// accountLocalPluginsSnapshot 一致）：找不到该插件（未装 / 非在线来源）返回 0。
// 供「删除墓碑是否已被本机更晚的安装盖过」判定使用（见 accountKeyTargetSatisfiedAt）。
// 只统计属于该 profile 的目录：同名插件可能在 web 与 desktop 各有一份，安装时间不同。
//
// 时间优先取本机安装台账（plugin_install_times.go：只有真的执行过安装才有记录）；台账没有时
// （功能引入前就装着、或在外部 pnpm/npm 安装）退回文件系统时间并固化一次——否则 pnpm 每次
// add 重建 node_modules 都会把这些「安装时间」刷成当前时刻，服务端已删除的插件会被判成本机更新。
func accountLocalPluginInstallTimeFor(profile, name string) int64 {
	if at := pluginInstallTimeLookup(profile, name); at > 0 {
		return at
	}
	at := accountFilesystemPluginInstallTimeFor(profile, name)
	if at > 0 {
		pluginInstallTimeNoteInstalled(profile, name, at)
	}
	return at
}

// accountFilesystemPluginInstallTimeFor 文件系统兜底（台账缺失时的一次性近似）：按 profile
// 过滤该插件的声明目录，再取包目录的安装时刻（语义与限制见上面的 accountLocalPluginInstallTime）。
func accountFilesystemPluginInstallTimeFor(profile, name string) int64 {
	for _, row := range buildPluginRows() {
		if row.Name != name {
			continue
		}
		if profile != "" && !profileContains(row.Profile, profile) {
			continue
		}
		if !isOnlinePluginSource(row.Source) {
			continue
		}
		locs := row.Locs
		if profile != "" {
			if scoped := dirsInProfile(row.Locs, profile); len(scoped) > 0 {
				locs = scoped
			}
		}
		return accountLocalPluginInstallTime(locs, row.Name)
	}
	return 0
}

// dirsInProfile 从插件的声明目录里筛出属于指定 profile 的那些（行可能横跨 web 与 desktop）。
func dirsInProfile(dirs []string, profile string) []string {
	var out []string
	for _, d := range dirs {
		if profileContains(profileLabelOf(d), profile) {
			out = append(out, d)
		}
	}
	return out
}

// accountLocalPluginsSnapshot 本机参与同步的在线插件快照（只含已生效、未处于待应用变更的插件）。
// 键为完整合并键 plugin:<profile>:<name>：同名插件在 web 与 desktop 里是两条独立记录。
func accountLocalPluginsSnapshot() map[string]accountLocalPlugin {
	marks := pluginPendingMarks()
	pending := map[string]bool{}
	for _, key := range accountPendingKeys() {
		pending[key] = true
	}
	out := map[string]accountLocalPlugin{}
	for _, row := range buildPluginRows() {
		if !isOnlinePluginSource(row.Source) {
			continue
		}
		if row.Disabled || row.PendingLocal {
			continue // 已禁用 / 待重指定：不是本机生效的插件
		}
		if _, ok := marks[row.Name]; ok {
			continue // 托盘内已登记待应用变更（按插件名作用于全部环境）：等它执行完再由批处理埋点上报
		}
		for _, profile := range syncedProfilesOf(row.Profile) {
			key := accountPluginKeyFor(profile, row.Name)
			if _, ok := out[key]; ok {
				continue // 同名多 spec：以首个行为准（与 accountLocalPluginValue 同口径）
			}
			if pending[key] {
				continue // 已是待生效改动：等用户点「重启生效」，此时不反向覆盖账号
			}
			// 版本按环境单独读：合并行的 Version 取的是第一个目录，同一插件在 web / desktop 可能
			// 版本不同（见 pluginRowValueInProfile）；该环境读不到版本即未装，不算生效插件。
			scoped := pluginRowValueInProfile(row, profile)
			if scoped.Version == "" {
				continue
			}
			out[key] = accountLocalPlugin{
				Profile:     profile,
				Name:        row.Name,
				Spec:        strings.TrimSpace(row.Spec),
				Source:      row.Source,
				Version:     scoped.Version,
				InstalledAt: accountLocalPluginInstallTimeFor(profile, row.Name),
			}
		}
	}
	return out
}

// accountLocalPluginsSnapshotFn 本机插件快照（测试可替换，避免依赖真实 dshHome 目录）。
var accountLocalPluginsSnapshotFn = accountLocalPluginsSnapshot

// accountReconcileLocalPlugins 把本机有、账号记录里没有（或在托盘外升高了版本）的在线插件补报上去。
//
// 为什么需要：插件埋点只覆盖「托盘内发起的变更」（见 reportPluginBatchChanges），而用户完全可能
// 用 npm / pnpm 直接装插件——那条路径不经过托盘，账号上永远没有这条记录，其它机器点多少次
// 「立即同步」都拉不到（2026-09-22 现场：B 机 npm 安装后，本机同步始终 0 条）。
//
// 判定规则（每个插件独立）：
//  1. 服务器上**没有**该 key 的记录 → 补报（action=install）——本机装得比账号已知状态更晚；
//  2. 服务器最新记录是**删除**（action=remove）：
//     - 服务器删除时间**晚于**本机安装时间 → 不报（本机这个是删除前的旧安装，删除方胜）；
//     - 本机安装时间更晚（删掉后又装回来）→ 补报（action=install）；
//  3. 服务器最新记录是安装/更新：本机版本**更高** → 补报（action=update，托盘外升高版本，
//     与 accountReconcileHarnessVersion 同口径）；版本更低或相同 → 不报（可能是意外回退，
//     不覆盖账号记录；差异由拉取阶段进入待生效，等用户点「重启生效」）。
//
// 返回本次补报的条数（记录留在本地队列里，由本次/后续上报送到服务器）。
func accountReconcileLocalPlugins(ctx context.Context, client *accountClient) int {
	if !accountLoggedIn() {
		return 0
	}
	heads, err := accountFetchOpHeads(ctx, client)
	if err != nil {
		if accountErrorCode(err) != accErrUnauthorized {
			logWarn("account", "插件对账扫描服务器记录失败（留待下次同步）: %v", err)
		}
		return 0
	}
	accountMu.Lock()
	pendingKeys := make(map[string]bool, len(accountCur.PendingOps))
	for _, op := range accountCur.PendingOps {
		pendingKeys[op.Key] = true
	}
	accountMu.Unlock()

	reported := 0
	for key, lp := range accountLocalPluginsSnapshotFn() {
		if pendingKeys[key] {
			reported++ // 本次同步的上报阶段已登记（前半程刚入队）：算作本次补报，不重复登记
			continue
		}
		head, ok := heads[key]
		if !ok {
			accountReportReconciledPlugin(lp, "install", "账号上没有该插件的记录")
			reported++
			continue
		}
		if head.Value.Action == "remove" {
			if lp.InstalledAt > 0 && lp.InstalledAt <= head.UpdatedAt {
				continue // 本机这个是服务器删除记录之前装的旧包：删除方胜，不把它装回来
			}
			accountReportReconciledPlugin(lp, "install", fmt.Sprintf("账号记录为已删除（%s），本机安装更新", formatAccountTime(head.UpdatedAt)))
			reported++
			continue
		}
		if lp.Version != "" && head.Value.Version != "" {
			switch cmp := compareVersions(lp.Version, head.Value.Version); {
			case cmp > 0:
				accountReportReconciledPlugin(lp, "update", fmt.Sprintf("本机版本更高（%s > %s）", lp.Version, head.Value.Version))
				reported++
			case cmp < 0:
				logInfo("account", "本机插件 %s（%s）版本低于账号记录（%s < %s）：按意外回退处理，不覆盖账号记录",
					lp.Name, lp.Profile, lp.Version, head.Value.Version)
			}
		}
	}
	return reported
}

// formatAccountTime 服务器时间戳的排障展示（0 或异常值给占位符）。
func formatAccountTime(ts int64) string {
	if ts <= 0 {
		return "时间未知"
	}
	return time.Unix(ts, 0).Local().Format("2006-01-02 15:04")
}

// accountReportReconciledPlugin 登记一条对账补报（入队 + 立刻试上报；失败留队列由后台重试）。
// 键按插件所属 profile 生成：桌面端环境的记录不会覆盖 web 环境的同名插件。
func accountReportReconciledPlugin(lp accountLocalPlugin, action, why string) {
	spec := portablePluginSpec(lp.Spec)
	if dir, ok := profileDirForEnv(lp.Profile); ok {
		if pinned, ok := pinnedPluginSpec(dir, lp.Name, spec); ok {
			spec = pinned // git 来源锁 commit（见 pinnedPluginSpec）
		}
	}
	val := pluginOpValue{Action: action, Spec: spec, Source: lp.Source, Version: lp.Version}
	if err := accountEnqueueOp(accountPluginKeyFor(lp.Profile, lp.Name), val); err != nil {
		logWarn("account", "插件对账补报登记失败 %s: %v", lp.Name, err)
		return
	}
	logInfo("account", "插件对账补报：%s（%s，%s，本机 v%s）", lp.Name, why, lp.Profile, lp.Version)
	accountSyncKick()
}

// accountServerHasKey 服务器上是否存在该 key 的记录（分页扫描；用于判定「服务器还没有
// 本机 Harness 版本记录」这一初始化补报条件）。
func accountServerHasKey(ctx context.Context, client *accountClient, key string) (bool, error) {
	accountMu.Lock()
	token := accountCur.Token
	accountMu.Unlock()
	if token == "" {
		return false, &accountError{Code: accErrUnauthorized, Message: "未登录"}
	}
	cursor := int64(0)
	for i := 0; i < accountOpsScanMaxPages; i++ {
		page, err := client.OpsSince(ctx, token, cursor, accountOpsPageSize)
		if err != nil {
			return false, err
		}
		for _, op := range page.Ops {
			if op.Key == key {
				return true, nil
			}
		}
		if !page.HasMore || page.Cursor <= cursor {
			return false, nil
		}
		cursor = page.Cursor
	}
	return false, nil
}

// accountOpsScanMaxPages 单次「按 key 扫描服务器记录」的页数上限（防御性：正常账号记录数极少）。
const accountOpsScanMaxPages = 20

// reportPluginBatchChanges 批处理结果确定后（含自愈/回退）上报成功的**在线**插件变更。
func reportPluginBatchChanges(tasks []*pluginOpTask) {
	if !accountLoggedIn() {
		return
	}
	changed := 0
	for _, t := range tasks {
		if t == nil || !t.ok || t.recordOnly {
			continue
		}
		// enable 只改本地激活状态，不在同步范围。install 由托盘安装动作产生：此前被跳过，
		// 于是「托盘内重装」没有自己的上报通道，只能等对账兜底——而对账一旦被待生效集合挡住
		// 就永远补不上去（2026-09-24 现场：重装 dsh-cost-meter 后账号记录始终停在 remove 墓碑）。
		if t.op != "install" && t.op != "update" && t.op != "remove" {
			continue
		}
		if !isOnlinePluginSource(t.row.Source) {
			continue
		}
		val := pluginOpValue{Action: t.op, Spec: t.row.Spec, Source: t.row.Source}
		if t.op == "install" || t.op == "update" {
			val.Version = t.newVer
			if val.Version == "" {
				val.Version = t.target
			}
			// spec 必须取**操作后**的依赖声明：t.row 是登记变更时的快照（升级前），照抄会让记录
			// 自相矛盾（spec=升级前的旧版本 / version=升级后的新版本）。2026-09-30 现场：另一台机器
			// 把 dsh-cost-meter 1.7.44 → 1.7.45，记录里 spec 仍是 1.7.44——本机点「重启生效」时照搬
			// 该 spec 把版本装回了 1.7.44，且这条记录永远判为「未满足」（界面常驻「1 项待同步」）。
			if s := profileDepSpecInDirs(t.locs, t.name); s != "" {
				val.Spec = s
			} else if val.Source == "npm" && val.Version != "" {
				// 读不到声明：退回安装到的精确版本（自身自洽）。其它来源不能这样改写——
				// 把 github spec 换成版本号会让对端去 npm 装同名包。
				val.Spec = val.Version
			}
		}
		val.Spec = portablePluginSpec(val.Spec)
		// 按插件所在环境逐个上报：同一插件可能同时装在 web 与 desktop（行级 locs 横跨两者）。
		// 声明里不含任何同步 profile（旧布局 profiles 根）时沿用默认 profile 的键，
		// 与扩展前的上报行为保持一致。
		profiles := syncedProfilesOf(t.row.Profile)
		if len(profiles) == 0 {
			profiles = []string{accountPluginProfile}
		}
		for _, profile := range profiles {
			rec := val
			// git 来源按环境锁 commit：同一条变更在两个环境装的可能是不同 HEAD，锁死后记录才幂等
			// （见 pinnedPluginSpec；逐环境读是因为两个环境的解析结果可能不同）。
			if dir, ok := profileDirForEnv(profile); ok {
				if pinned, ok := pinnedPluginSpec(dir, t.name, rec.Spec); ok {
					rec.Spec = pinned
				}
			}
			if err := accountEnqueueOp(accountPluginKeyFor(profile, t.name), rec); err != nil {
				continue
			}
			// 安装时刻台账：托盘内的安装/卸载与同步应用同口径（见 plugin_install_times.go）。
			if t.op == "remove" {
				pluginInstallTimeForget(profile, t.name)
			} else {
				pluginInstallTimeNoteInstalled(profile, t.name, pluginInstallTimeNow())
			}
			changed += 1
		}
	}
	if changed > 0 {
		accountSyncKick()
	}
}

package main

import (
	"fmt"
	"net/url"
	"runtime"
	"strings"
	"sync"
	"time"
)

// ==================== 第三方（fork）macOS Intel 桌面端构建 ====================
//
// 官方桌面端自 0.2.1-rc.4 起不再提供 mac-x64 更新，Intel Mac 需要一份持续跟随上游发版的
// 构建。该构建由 fork 的 GitHub Actions 调官方 unsigned 入口产出：ad-hoc 签名、未公证、
// 不写 app-update.yml。因此：
//   - 来源判定：已安装 App 缺少 app-update.yml 即视为第三方构建；
//   - 更新：第三方 App 自身没有更新源，由托盘按本文件的 feed 下载新 DMG；
//   - 安全：固定 fork 仓库、必须带 sha512、非官方版本每次下载前由用户显式确认；
//     用户拒绝时回退官方候选（而不是直接放弃更新）。

const (
	// defaultUnofficialDesktopFeed 第三方构建的稳定更新清单（fork 最新 release 的资产）。
	defaultUnofficialDesktopFeed = "https://github.com/refyon/deepseek-harness/releases/latest/download/unofficial-mac-x64.yml"
	// unofficialDesktopFeedOff 显式关闭第三方构建通道的配置值。
	unofficialDesktopFeedOff = "off"

	desktopOriginOfficial   = "official"
	desktopOriginUnofficial = "unofficial"
)

// 第三方构建确认弹窗的三个选择（平台无关，供 darwin 实现与调用方共用）。
const (
	unofficialDialogCancel = iota
	unofficialDialogOfficial
	unofficialDialogInstall
)

// desktopUnofficialFeedOverride 来自 config.json 的 desktopUnofficialFeed：
// 空 = 内置 fork feed；off/none = 关闭。var 便于单测覆盖。
var desktopUnofficialFeedOverride string

// desktopUnofficialFeedURL 当前生效的第三方更新源；空表示不启用。
func desktopUnofficialFeedURL() string {
	v := strings.TrimSpace(desktopUnofficialFeedOverride)
	if strings.EqualFold(v, unofficialDesktopFeedOff) || strings.EqualFold(v, "none") {
		return ""
	}
	if v != "" {
		return v
	}
	return defaultUnofficialDesktopFeed
}

// desktopHostGOOS/desktopHostGOARCH 本机平台（var 而非直接读 runtime：单测据此验证
// 「Windows / Apple Silicon 只查询官方版本、不查询第三方构建」的门禁）。
var (
	desktopHostGOOS   = runtime.GOOS
	desktopHostGOARCH = runtime.GOARCH
)

// desktopUnofficialAvailable 是否在本机启用第三方通道：仅 Intel Mac。
// Windows 与 Apple Silicon 仍会走「查询最新版本」弹层，但只查询官方构建。
func desktopUnofficialAvailable() bool {
	return desktopHostGOOS == "darwin" && desktopHostGOARCH == "amd64" && desktopUnofficialFeedURL() != ""
}

// desktopUnofficialSource 从 feed 地址推出展示用来源（github.com/<owner>/<repo>）。
func desktopUnofficialSource(feedURL string) string {
	u, err := url.Parse(strings.TrimSpace(feedURL))
	if err != nil || strings.TrimSpace(u.Host) == "" {
		return strings.TrimSpace(feedURL)
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if strings.EqualFold(u.Host, "github.com") && len(parts) >= 2 {
		return "github.com/" + parts[0] + "/" + parts[1]
	}
	return u.Host
}

// desktopUnofficialReleasesURL 第三方构建的 Release 列表页（安装确认弹窗里的「查看构建详情」链接）。
func desktopUnofficialReleasesURL(feedURL string) string {
	u, err := url.Parse(strings.TrimSpace(feedURL))
	if err != nil || strings.TrimSpace(u.Host) == "" {
		return ""
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if strings.EqualFold(u.Host, "github.com") && len(parts) >= 2 {
		return "https://github.com/" + parts[0] + "/" + parts[1] + "/releases"
	}
	return strings.TrimRight(feedURL, "/")
}

// desktopCandidate 一个可安装的桌面端候选（官方或第三方）。
type desktopCandidate struct {
	feed         desktopFeed
	installerURL string
	hasSum       bool
	unofficial   bool
}

func (c desktopCandidate) version() string { return strings.TrimSpace(c.feed.Version) }

// usable 版本号与安装包地址都齐备才算可用候选。
func (c desktopCandidate) usable() bool {
	return c.version() != "" && strings.TrimSpace(c.installerURL) != ""
}

// officialDesktopCandidate 拉官方更新清单并校验安装包地址（白名单仍只放行 *.deepseek.com）。
// 已安装时优先用 App 自带的 app-update.yml，未安装/第三方构建时回落到平台兜底 feed。
func officialDesktopCandidate(info desktopAppInfo) (desktopCandidate, error) {
	feedURL := strings.TrimSpace(info.FeedURL)
	if feedURL == "" {
		feedURL = desktopFeedURL("", "", runtime.GOOS, runtime.GOARCH)
	}
	feed, err := fetchDesktopFeed(feedURL)
	if err != nil {
		return desktopCandidate{}, fmt.Errorf("无法获取桌面端更新清单：%w", err)
	}
	installer, hasSum := desktopInstallerURL(feed, runtime.GOOS)
	if installer == "" || !isDesktopUpdateAssetURL(installer) {
		return desktopCandidate{}, fmt.Errorf("官方更新源中没有可用的安装包地址")
	}
	return desktopCandidate{feed: feed, installerURL: installer, hasSum: hasSum}, nil
}

// fetchUnofficialDesktopFeed 拉第三方清单：GitHub 主机走现有镜像链（国内直连很慢）。
func fetchUnofficialDesktopFeed(feedURL string) (desktopFeed, error) {
	body, err := getWithMirrors(mirrorCandidates(feedURL), pluginCheckDeadline)
	if err != nil {
		return desktopFeed{}, err
	}
	feed := parseDesktopFeed(string(body))
	if strings.TrimSpace(feed.Version) == "" {
		return desktopFeed{}, fmt.Errorf("更新清单缺少版本号")
	}
	return feed, nil
}

// unofficialDesktopCandidate 拉第三方清单并校验（仅 Intel Mac）。
func unofficialDesktopCandidate() (desktopCandidate, error) {
	feedURL := desktopUnofficialFeedURL()
	if feedURL == "" {
		return desktopCandidate{}, nil
	}
	feed, err := fetchUnofficialDesktopFeed(feedURL)
	if err != nil {
		return desktopCandidate{}, fmt.Errorf("获取第三方构建信息失败：%w", err)
	}
	return buildUnofficialCandidate(feed, feedURL)
}

// buildUnofficialCandidate 把第三方清单转成候选：必须落在 fork 仓库内且带校验和，
// 缺校验和/地址越界一律拒绝（不能把用户交给一个无法验证的安装包）。
func buildUnofficialCandidate(feed desktopFeed, feedURL string) (desktopCandidate, error) {
	installer, hasSum := desktopInstallerURL(feed, runtime.GOOS)
	if installer == "" {
		return desktopCandidate{}, fmt.Errorf("第三方更新清单中没有安装包地址")
	}
	if !hasSum {
		return desktopCandidate{}, fmt.Errorf("第三方更新清单未提供校验和，已拒绝")
	}
	if !isUnofficialDesktopAssetURL(installer, feedURL) {
		return desktopCandidate{}, fmt.Errorf("第三方安装包地址不在可信来源内")
	}
	return desktopCandidate{feed: feed, installerURL: installer, hasSum: true, unofficial: true}, nil
}

// isUnofficialDesktopAssetURL 第三方安装包白名单：
//   - feed 在 github.com 时，资产必须来自同一 owner/repo 的 releases/download 路径；
//   - 自建/镜像 feed 时，资产必须与 feed 同 host（实际下载仍会再展开镜像链）。
func isUnofficialDesktopAssetURL(assetURL, feedURL string) bool {
	au, err := url.Parse(strings.TrimSpace(assetURL))
	if err != nil || au.Scheme != "https" || strings.TrimSpace(au.Host) == "" {
		return false
	}
	fu, err := url.Parse(strings.TrimSpace(feedURL))
	if err != nil || fu.Scheme != "https" {
		return false
	}
	if !strings.EqualFold(fu.Host, "github.com") {
		return strings.EqualFold(au.Host, fu.Host)
	}
	if !strings.EqualFold(au.Host, "github.com") {
		return false
	}
	feedParts := strings.Split(strings.Trim(fu.Path, "/"), "/")
	assetParts := strings.Split(strings.Trim(au.Path, "/"), "/")
	if len(feedParts) < 2 || len(assetParts) < 5 {
		return false
	}
	return strings.EqualFold(feedParts[0], assetParts[0]) &&
		strings.EqualFold(feedParts[1], assetParts[1]) &&
		assetParts[2] == "releases" && assetParts[3] == "download"
}

// pickDesktopCandidate 在官方/第三方候选之间选版本更高者（相同取官方），
// 第二个返回值表示「选中的是第三方，下载前必须用户确认」。
func pickDesktopCandidate(official desktopCandidate, officialErr error, unofficial desktopCandidate, unofficialErr error) (desktopCandidate, bool, error) {
	if officialErr != nil && unofficialErr != nil {
		return desktopCandidate{}, false, fmt.Errorf("%v；%v", officialErr, unofficialErr)
	}
	if unofficialErr != nil || !unofficial.usable() {
		if officialErr != nil {
			return desktopCandidate{}, false, officialErr
		}
		return official, false, nil
	}
	if !official.usable() {
		return unofficial, true, nil
	}
	if compareVersions(unofficial.version(), official.version()) > 0 {
		return unofficial, true, nil
	}
	return official, false, nil
}

// buildDesktopUpdateResult 把候选整理成设置页「检查更新」的结果；
// 第三方版本更新时附带 note，供前端在版本号后标注来源。
func buildDesktopUpdateResult(current string, chosen desktopCandidate, needConfirm bool) ModuleUpdate {
	out := ModuleUpdate{Current: current}
	if !chosen.usable() {
		out.Error = "更新清单中没有可用的安装包地址。"
		return out
	}
	out.Latest = chosen.version()
	if isNewerVersion(chosen.version(), current) {
		out.HasUpdate = true
		if needConfirm {
			out.Note = T("第三方构建（非官方）")
		}
	} else {
		out.Latest = withV(current)
	}
	return out
}

// dialogOfficialVersion 确认弹窗里展示的「官方版本」：官方信息不可用时留空，由弹窗显示占位符。
func dialogOfficialVersion(official desktopCandidate, err error) string {
	if err != nil || !official.usable() {
		return ""
	}
	return official.version()
}

// resolveDesktopCandidates 取两个候选（不可用时对应 err 为 nil、候选为零值），
// 供安装/更新/检查三处共用，避免各自漏掉第三方通道。
func resolveDesktopCandidates(info desktopAppInfo) (desktopCandidate, error, desktopCandidate, error) {
	official, officialErr := officialDesktopCandidate(info)
	var unofficial desktopCandidate
	var unofficialErr error
	if desktopUnofficialAvailable() {
		unofficial, unofficialErr = unofficialDesktopCandidate()
	}
	return official, officialErr, unofficial, unofficialErr
}

// ==================== 安装向导（前端确认弹窗的数据源） ====================

// DesktopInstallPlan 「安装桌面端」弹窗需要的数据：两边的版本、默认选中的来源与详情链接。
// 前端先弹「查询中」，拿到计划后：官方最新就直接下载；第三方更新才显示确认弹窗。
type DesktopInstallPlan struct {
	OfficialVersion   string `json:"officialVersion"`
	UnofficialVersion string `json:"unofficialVersion"`
	Selected          string `json:"selected"` // official | unofficial
	SourceURL         string `json:"sourceUrl"`
	Error             string `json:"error"`
}

// 安装计划缓存：弹窗查询与随后的下载是两次绑定调用，缓存避免第二次再等一遍网络
// （用户确认后点下载却静默卡 7 秒）。TTL 内的候选仍然带校验和，重复使用是安全的。
var (
	desktopInstallPlanMu     sync.Mutex
	desktopInstallPlanAt     time.Time
	desktopPlanOfficial      desktopCandidate
	desktopPlanOfficialErr   error
	desktopPlanUnofficial    desktopCandidate
	desktopPlanUnofficialErr error
)

const desktopInstallPlanTTL = 5 * time.Minute

// storeDesktopInstallPlan 记录本次解析结果，供随后 5 分钟内的下载直接复用。
func storeDesktopInstallPlan(official desktopCandidate, officialErr error, unofficial desktopCandidate, unofficialErr error) {
	desktopInstallPlanMu.Lock()
	desktopInstallPlanAt = time.Now()
	desktopPlanOfficial, desktopPlanOfficialErr = official, officialErr
	desktopPlanUnofficial, desktopPlanUnofficialErr = unofficial, unofficialErr
	desktopInstallPlanMu.Unlock()
}

// loadDesktopInstallPlan 取 TTL 内的缓存；过期返回 ok=false（调用方重新拉取）。
func loadDesktopInstallPlan() (desktopCandidate, error, desktopCandidate, error, bool) {
	desktopInstallPlanMu.Lock()
	defer desktopInstallPlanMu.Unlock()
	if desktopInstallPlanAt.IsZero() || time.Since(desktopInstallPlanAt) > desktopInstallPlanTTL {
		return desktopCandidate{}, nil, desktopCandidate{}, nil, false
	}
	return desktopPlanOfficial, desktopPlanOfficialErr, desktopPlanUnofficial, desktopPlanUnofficialErr, true
}

// GetDesktopInstallPlan 「安装桌面端」点击后的第一步：解析官方与第三方版本并给出默认来源。
// 前端负责在调用期间展示「查询中」。
func (a *App) GetDesktopInstallPlan() DesktopInstallPlan {
	plan := DesktopInstallPlan{SourceURL: desktopUnofficialReleasesURL(desktopUnofficialFeedURL())}
	if pluginBatchRunning() {
		plan.Error = "正在批量处理插件（更新/删除），请等待完成后再安装桌面端。"
		return plan
	}
	info := desktopApp()
	if info.Installed {
		plan.Error = "已检测到桌面端，无需重复安装。"
		return plan
	}
	official, officialErr, unofficial, unofficialErr := resolveDesktopCandidates(info)
	storeDesktopInstallPlan(official, officialErr, unofficial, unofficialErr)
	if officialErr == nil && official.usable() {
		plan.OfficialVersion = official.version()
	}
	if unofficialErr == nil && unofficial.usable() {
		plan.UnofficialVersion = unofficial.version()
	}
	chosen, needConfirm, err := pickDesktopCandidate(official, officialErr, unofficial, unofficialErr)
	if err != nil || !chosen.usable() {
		plan.Error = "获取桌面端安装包信息失败："
		if err != nil {
			plan.Error += "\n" + err.Error()
		}
		return plan
	}
	plan.Selected = "official"
	if needConfirm {
		plan.Selected = "unofficial"
	}
	return plan
}

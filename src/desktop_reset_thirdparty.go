package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// ==================== 第三方构建（macOS Intel）重置支持 ====================
//
// 官方已停止 Intel 桌面端更新；重置列表除官方版本外，还需能选社区自动构建的版本。
// 列表来自 fork 的 GitHub Releases（保留最近若干次构建），每个版本带 DMG 与 electron-builder
// 清单（含 sha512）。执行重置时按 release 资产下载、校验后覆盖安装，与官方重置走同一条
// 「准备安装包 → 结束运行中桌面端 → 覆盖 .app → 校验版本」流程。

const thirdPartyReleasesAPI = "https://api.github.com/repos/refyon/deepseek-harness/releases"

// thirdPartyInstallerMinSize 下载完整性下限沿用官方安装包口径（var 便于单测调小）。
var thirdPartyInstallerNameRe = regexp.MustCompile(`^deepseek-harness-(.+)-mac-x64-unsigned\.dmg$`)

type thirdPartyRelease struct {
	Tag     string
	Version string
	DMGURL  string
	FeedURL string
	Size    int64
}

// thirdPartyVersionFromTag 从 release tag（unofficial-dsh-v<版本>）解析版本号。
func thirdPartyVersionFromTag(tag string) (string, bool) {
	const prefix = "unofficial-dsh-v"
	if !strings.HasPrefix(tag, prefix) {
		return "", false
	}
	v := strings.TrimPrefix(tag, prefix)
	if !validResetTarget(v) {
		return "", false
	}
	return v, true
}

// parseThirdPartyReleases 解析 GitHub Releases 列表 → 可重置的第三方版本（新→旧）。
// 只保留同时带 DMG 的 release；清单缺失时仍可选，但执行期会因无校验和拒绝。
func parseThirdPartyReleases(body []byte) ([]thirdPartyRelease, error) {
	var releases []struct {
		TagName string `json:"tag_name"`
		Draft   bool   `json:"draft"`
		Assets  []struct {
			Name string `json:"name"`
			Size int64  `json:"size"`
			URL  string `json:"browser_download_url"`
		} `json:"assets"`
	}
	if err := json.Unmarshal(body, &releases); err != nil {
		return nil, err
	}
	out := make([]thirdPartyRelease, 0, len(releases))
	for _, r := range releases {
		if r.Draft {
			continue
		}
		version, ok := thirdPartyVersionFromTag(r.TagName)
		if !ok {
			continue
		}
		wantDMG := fmt.Sprintf("deepseek-harness-%s-mac-x64-unsigned.dmg", version)
		rel := thirdPartyRelease{Tag: r.TagName, Version: version}
		for _, a := range r.Assets {
			switch a.Name {
			case wantDMG:
				rel.DMGURL, rel.Size = a.URL, a.Size
			case "unofficial-mac-x64.yml":
				rel.FeedURL = a.URL
			}
		}
		if rel.DMGURL == "" {
			continue // 没有 DMG 的版本无法重装
		}
		out = append(out, rel)
	}
	sort.Slice(out, func(i, j int) bool { return compareVersions(out[i].Version, out[j].Version) > 0 })
	return out, nil
}

// thirdPartyResetOptions 第三方构建可选版本（仅 macOS Intel 且第三方通道启用）。
func thirdPartyResetOptions() ([]ResetVersionOption, error) {
	if !desktopUnofficialAvailable() {
		return nil, nil
	}
	body, err := getWithMirrors(mirrorCandidates(thirdPartyReleasesAPI+"?per_page=30"), pluginCheckDeadline)
	if err != nil {
		return nil, fmt.Errorf("查询第三方构建列表失败：%w", err)
	}
	releases, err := parseThirdPartyReleases(body)
	if err != nil {
		return nil, fmt.Errorf("解析第三方构建列表失败：%w", err)
	}
	opts := make([]ResetVersionOption, 0, len(releases))
	for _, r := range releases {
		opts = append(opts, ResetVersionOption{
			Version:    r.Version,
			Prerelease: !isStableVersion(r.Version),
			ThirdParty: true,
		})
	}
	return opts, nil
}

// thirdPartyInstallerInfo 取某个第三方版本的 DMG 与清单地址。
func thirdPartyInstallerInfo(version string) (dmgURL, feedURL string, size int64, err error) {
	apiURL := fmt.Sprintf("%s/tags/unofficial-dsh-v%s", thirdPartyReleasesAPI, version)
	body, err := getWithMirrors(mirrorCandidates(apiURL), pluginCheckDeadline)
	if err != nil {
		return "", "", 0, fmt.Errorf("查询第三方构建 %s 失败：%w", withV(version), err)
	}
	var rel struct {
		TagName string `json:"tag_name"`
		Assets  []struct {
			Name string `json:"name"`
			Size int64  `json:"size"`
			URL  string `json:"browser_download_url"`
		} `json:"assets"`
	}
	if err := json.Unmarshal(body, &rel); err != nil {
		return "", "", 0, fmt.Errorf("解析第三方构建 %s 失败：%w", withV(version), err)
	}
	if tagVersion, ok := thirdPartyVersionFromTag(rel.TagName); ok && tagVersion != version {
		return "", "", 0, fmt.Errorf("第三方构建版本不符：%s != %s", tagVersion, version)
	}
	want := fmt.Sprintf("deepseek-harness-%s-mac-x64-unsigned.dmg", version)
	for _, a := range rel.Assets {
		switch a.Name {
		case want:
			dmgURL, size = a.URL, a.Size
		case "unofficial-mac-x64.yml":
			feedURL = a.URL
		}
	}
	if dmgURL == "" {
		return "", "", 0, fmt.Errorf("第三方构建 %s 没有可用的 macOS 安装包", withV(version))
	}
	return dmgURL, feedURL, size, nil
}

// thirdPartyInstallerChecksum 读取该版本 release 内清单的 sha512（必须存在，否则拒绝安装）。
func thirdPartyInstallerChecksum(feedURL, version string) (string, error) {
	if strings.TrimSpace(feedURL) == "" {
		return "", errors.New("第三方构建缺少校验清单，已中止")
	}
	body, err := getWithMirrors(mirrorCandidates(feedURL), pluginCheckDeadline)
	if err != nil {
		return "", fmt.Errorf("读取第三方构建校验清单失败：%w", err)
	}
	feed := parseDesktopFeed(string(body))
	if strings.TrimSpace(feed.Version) != version {
		return "", fmt.Errorf("第三方构建校验清单版本不符：%s", orDash(feed.Version))
	}
	if strings.TrimSpace(feed.SHA512) == "" {
		return "", errors.New("第三方构建缺少校验和，已中止")
	}
	return strings.TrimSpace(feed.SHA512), nil
}

// parseThirdPartyInstallerName 第三方安装包命名：deepseek-harness-<版本>-mac-x64-unsigned.dmg。
func parseThirdPartyInstallerName(base string) (string, bool) {
	name := filepath.Base(strings.TrimSpace(base))
	m := thirdPartyInstallerNameRe.FindStringSubmatch(name)
	if m == nil || !validResetTarget(m[1]) {
		return "", false
	}
	return m[1], true
}

// validateThirdPartyInstaller 校验下载/选择的第三方 DMG（命名 + 体积）。
func validateThirdPartyInstaller(path, source string) (ResetLocalInstaller, error) {
	p := strings.TrimSpace(path)
	if p == "" {
		return ResetLocalInstaller{}, errors.New("未选择安装包")
	}
	st, err := os.Stat(p)
	if err != nil || st.IsDir() {
		return ResetLocalInstaller{}, errors.New("文件不存在或不可读")
	}
	version, ok := parseThirdPartyInstallerName(filepath.Base(p))
	if !ok {
		return ResetLocalInstaller{}, errors.New("文件名不是第三方桌面端安装包命名（应形如 deepseek-harness-<版本>-mac-x64-unsigned.dmg）")
	}
	if st.Size() < desktopInstallerMinSize {
		return ResetLocalInstaller{}, fmt.Errorf("文件体积仅 %s，下载可能未完成", formatInstallerSize(st.Size()))
	}
	return ResetLocalInstaller{
		Version:  version,
		Path:     p,
		FileName: filepath.Base(p),
		Size:     st.Size(),
		Source:   source,
	}, nil
}

// resolveThirdPartyResetInstaller 下载指定第三方版本并校验（sha512 必须通过）。
func resolveThirdPartyResetInstaller(info desktopAppInfo, targetVersion string, splash *SplashState) (desktopResetInstaller, error) {
	target := strings.TrimSpace(targetVersion)
	if target == "" {
		target = strings.TrimSpace(info.Version)
	}
	if target == "" || !validResetTarget(target) {
		return desktopResetInstaller{}, fmt.Errorf("目标版本 %q 格式非法，请重新打开弹窗选择", target)
	}
	dmgURL, feedURL, _, err := thirdPartyInstallerInfo(target)
	if err != nil {
		return desktopResetInstaller{}, err
	}
	if !isUnofficialDesktopAssetURL(dmgURL, defaultUnofficialDesktopFeed) {
		return desktopResetInstaller{}, errors.New("第三方安装包地址不在可信来源内，已中止")
	}
	sha512, err := thirdPartyInstallerChecksum(feedURL, target)
	if err != nil {
		return desktopResetInstaller{}, err
	}
	dest, err := desktopInstallerPathFn(dmgURL)
	if err != nil {
		return desktopResetInstaller{}, fmt.Errorf("无法准备安装包存放目录：%v", err)
	}
	// 上次下载已完成但后续步骤失败时直接复用（校验和通过才用），避免每次重试都重下 300MB。
	if st, serr := os.Stat(dest); serr == nil && st.Mode().IsRegular() {
		if ins, verr := validateThirdPartyInstaller(dest, "downloads"); verr == nil {
			if serr := verifyFileSHA512(dest, sha512); serr == nil {
				log.Printf("desktop reset: reuse verified installer %s", ins.FileName)
				return desktopResetInstaller{ResetLocalInstaller: ins}, nil
			}
		}
		log.Printf("desktop reset: existing installer unusable, redownloading")
		_ = os.Remove(dest)
	}
	splash.Update(fmt.Sprintf(T("正在下载桌面端安装包 %s…"), withV(target)), 0.3)
	if derr := downloadFileWithProgressFn(context.Background(), dmgURL, dest, func(pct float64) {
		splash.Update(fmt.Sprintf(T("正在下载桌面端安装包 %s…"), withV(target)), 0.3+0.4*pct)
	}); derr != nil {
		return desktopResetInstaller{}, fmt.Errorf("下载第三方桌面端安装包失败：%v", derr)
	}
	ins, verr := validateThirdPartyInstaller(dest, "downloads")
	if verr != nil {
		_ = os.Remove(dest)
		return desktopResetInstaller{}, verr
	}
	if serr := verifyFileSHA512(dest, sha512); serr != nil {
		_ = os.Remove(dest)
		return desktopResetInstaller{}, serr
	}
	log.Printf("desktop reset: third-party installer %s verified", ins.FileName)
	return desktopResetInstaller{ResetLocalInstaller: ins, Downloaded: true}, nil
}

// mergeDesktopResetOptions 合并官方/本地/第三方候选：按版本去重（先出现者优先），新→旧排序。
func mergeDesktopResetOptions(base, extra []ResetVersionOption) []ResetVersionOption {
	seen := make(map[string]bool, len(base)+len(extra))
	out := make([]ResetVersionOption, 0, len(base)+len(extra))
	for _, group := range [][]ResetVersionOption{base, extra} {
		for _, o := range group {
			if o.Version == "" || seen[o.Version] {
				continue
			}
			seen[o.Version] = true
			out = append(out, o)
		}
	}
	sort.Slice(out, func(i, j int) bool { return compareVersions(out[i].Version, out[j].Version) > 0 })
	return out
}

func hasResetOption(opts []ResetVersionOption, version string) bool {
	for _, o := range opts {
		if o.Version == version {
			return true
		}
	}
	return false
}

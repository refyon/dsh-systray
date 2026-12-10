package main

import (
	"os"
	"path/filepath"
	"testing"
)

// TestDesktopUnofficialFeedURLConfig 第三方 feed 的默认值 / 覆盖 / 关闭三种配置。
func TestDesktopUnofficialFeedURLConfig(t *testing.T) {
	prev := desktopUnofficialFeedOverride
	t.Cleanup(func() { desktopUnofficialFeedOverride = prev })

	desktopUnofficialFeedOverride = ""
	if got := desktopUnofficialFeedURL(); got != defaultUnofficialDesktopFeed {
		t.Fatalf("默认应使用内置 fork feed，got %q", got)
	}
	for _, off := range []string{"off", "none", " OFF "} {
		desktopUnofficialFeedOverride = off
		if got := desktopUnofficialFeedURL(); got != "" {
			t.Fatalf("配置 %q 应关闭第三方通道，got %q", off, got)
		}
	}
	desktopUnofficialFeedOverride = "https://example.com/feed.yml"
	if got := desktopUnofficialFeedURL(); got != "https://example.com/feed.yml" {
		t.Fatalf("覆盖值未生效：%q", got)
	}
}

// TestDesktopUnofficialSource 展示来源从 feed 地址推导为 github.com/<owner>/<repo>。
func TestDesktopUnofficialSource(t *testing.T) {
	cases := map[string]string{
		defaultUnofficialDesktopFeed:     "github.com/refyon/deepseek-harness",
		"https://example.com/x/feed.yml": "example.com",
	}
	for in, want := range cases {
		if got := desktopUnofficialSource(in); got != want {
			t.Fatalf("source(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestIsUnofficialDesktopAssetURL 第三方安装包白名单：GitHub 固定仓库，自建 feed 同 host。
func TestIsUnofficialDesktopAssetURL(t *testing.T) {
	feed := defaultUnofficialDesktopFeed
	good := "https://github.com/refyon/deepseek-harness/releases/download/unofficial-dsh-v1/x.dmg"
	if !isUnofficialDesktopAssetURL(good, feed) {
		t.Fatal("同仓库 release 资产应放行")
	}
	bad := []string{
		"https://github.com/other/deepseek-harness/releases/download/t/x.dmg",
		"https://github.com/refyon/other/releases/download/t/x.dmg",
		"https://download.deepseek.com/x.dmg",
		"http://github.com/refyon/deepseek-harness/releases/download/t/x.dmg",
		"https://github.com/refyon/deepseek-harness/archive/t/x.dmg",
	}
	for _, u := range bad {
		if isUnofficialDesktopAssetURL(u, feed) {
			t.Fatalf("应拒绝：%s", u)
		}
	}
	selfFeed := "https://mirror.example.com/feed.yml"
	if !isUnofficialDesktopAssetURL("https://mirror.example.com/x.dmg", selfFeed) {
		t.Fatal("自建 feed 同 host 资产应放行")
	}
	if isUnofficialDesktopAssetURL("https://evil.example.com/x.dmg", selfFeed) {
		t.Fatal("自建 feed 跨 host 资产应拒绝")
	}
}

// TestBuildUnofficialCandidate 第三方清单必须带校验和、地址必须在可信仓库内。
func TestBuildUnofficialCandidate(t *testing.T) {
	feed := desktopFeed{
		Version: "0.2.3-alpha.4",
		URL:     "https://github.com/refyon/deepseek-harness/releases/download/unofficial-dsh-v0.2.3-alpha.4/deepseek-harness-0.2.3-alpha.4-mac-x64-unsigned.dmg",
		SHA512:  "UN4sbMLpx1P0MMTTd+KXUnGhYeg8lIcX69tsCtQTVaDQoqhnv7cDH//SAyTXXcQQuBciEhLccvl90bQ/GoC7Sg==",
	}
	got, err := buildUnofficialCandidate(feed, defaultUnofficialDesktopFeed)
	if err != nil {
		t.Fatalf("合法清单不应报错：%v", err)
	}
	if !got.unofficial || !got.hasSum || got.version() != feed.Version {
		t.Fatalf("候选字段不符：%+v", got)
	}

	noSum := feed
	noSum.SHA512 = ""
	if _, err := buildUnofficialCandidate(noSum, defaultUnofficialDesktopFeed); err == nil {
		t.Fatal("缺少校验和的清单必须拒绝")
	}

	wrongRepo := feed
	wrongRepo.URL = "https://github.com/evil/deepseek-harness/releases/download/t/x.dmg"
	if _, err := buildUnofficialCandidate(wrongRepo, defaultUnofficialDesktopFeed); err == nil {
		t.Fatal("非 fork 仓库的资产必须拒绝")
	}
}

// TestPickDesktopCandidate 版本取高者、同版本取官方、单边失败回退另一边、
// 第三方胜出时必须标记「需要用户确认」。
func TestPickDesktopCandidate(t *testing.T) {
	official := desktopCandidate{feed: desktopFeed{Version: "0.2.1-rc.4"}, installerURL: "https://download.deepseek.com/x.dmg"}
	unofficial := desktopCandidate{feed: desktopFeed{Version: "0.2.3-alpha.4"}, installerURL: "https://github.com/refyon/deepseek-harness/releases/download/t/x.dmg", hasSum: true, unofficial: true}

	cases := []struct {
		name           string
		official       desktopCandidate
		officialErr    error
		unofficial     desktopCandidate
		unofficialErr  error
		wantUnofficial bool
		wantConfirm    bool
		wantErr        bool
	}{
		{"第三方更新", official, nil, unofficial, nil, true, true, false},
		{"官方更新", desktopCandidate{feed: desktopFeed{Version: "0.2.4"}, installerURL: "https://download.deepseek.com/x.dmg"}, nil, unofficial, nil, false, false, false},
		{"同版本取官方", desktopCandidate{feed: desktopFeed{Version: unofficial.version()}, installerURL: "https://download.deepseek.com/x.dmg"}, nil, unofficial, nil, false, false, false},
		{"官方失败回退第三方", desktopCandidate{}, os.ErrNotExist, unofficial, nil, true, true, false},
		{"第三方失败回退官方", official, nil, desktopCandidate{}, os.ErrNotExist, false, false, false},
		{"两边都失败", desktopCandidate{}, os.ErrNotExist, desktopCandidate{}, os.ErrNotExist, false, false, true},
		{"第三方不可用", official, nil, desktopCandidate{}, nil, false, false, false},
	}
	for _, tc := range cases {
		got, confirm, err := pickDesktopCandidate(tc.official, tc.officialErr, tc.unofficial, tc.unofficialErr)
		if (err != nil) != tc.wantErr {
			t.Fatalf("%s: err=%v, wantErr=%v", tc.name, err, tc.wantErr)
		}
		if tc.wantErr {
			continue
		}
		if got.unofficial != tc.wantUnofficial || confirm != tc.wantConfirm {
			t.Fatalf("%s: got unofficial=%v confirm=%v, want %v/%v", tc.name, got.unofficial, confirm, tc.wantUnofficial, tc.wantConfirm)
		}
	}
}

// TestBuildDesktopUpdateResult 检查结果：第三方有更新时附 note，无更新时回显当前版本。
func TestBuildDesktopUpdateResult(t *testing.T) {
	uno := desktopCandidate{feed: desktopFeed{Version: "0.2.3-alpha.4"}, installerURL: "x", unofficial: true}
	out := buildDesktopUpdateResult("0.2.1-rc.4", uno, true)
	if !out.HasUpdate || out.Latest != "0.2.3-alpha.4" || out.Note == "" {
		t.Fatalf("第三方更新结果不符：%+v", out)
	}
	same := buildDesktopUpdateResult("0.2.3-alpha.4", uno, true)
	if same.HasUpdate || same.Latest != withV("0.2.3-alpha.4") {
		t.Fatalf("无更新结果不符：%+v", same)
	}
	empty := buildDesktopUpdateResult("0.2.1-rc.4", desktopCandidate{}, false)
	if empty.Error == "" {
		t.Fatal("空候选应返回错误说明")
	}
}

// TestFinalizeDesktopAppOrigin 来源判定：缺少 app-update.yml = 第三方构建，存在 = 官方。
func TestFinalizeDesktopAppOrigin(t *testing.T) {
	dir := t.TempDir()
	info := desktopAppInfo{Installed: true, Version: "0.2.3-alpha.4", DisplayPath: "/Applications/DeepSeek Harness.app", ResourcesDir: dir}
	if got := finalizeDesktopApp(info); got.Origin != desktopOriginUnofficial {
		t.Fatalf("无 app-update.yml 应判为第三方构建，got %q", got.Origin)
	}
	yml := "provider: generic\nurl: https://download.deepseek.com/dsh-desk/feeds/mac-x64/\nchannel: nightly\n"
	if err := os.WriteFile(filepath.Join(dir, "app-update.yml"), []byte(yml), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := finalizeDesktopApp(info); got.Origin != desktopOriginOfficial {
		t.Fatalf("有 app-update.yml 应判为官方，got %q", got.Origin)
	}
}

// TestUnofficialDialogTextTranslated 确认弹窗文案（含长模板）在英文界面有译文，
// 防止以后改文案只改 Go 字面量、漏掉 i18nEnMap。
func TestUnofficialDialogTextTranslated(t *testing.T) {
	prev := curLang
	curLang = "en"
	t.Cleanup(func() { curLang = prev })

	key := "官方已停止 Intel Mac 版本更新（官方 Intel 最新为 %s），第三方自动构建提供了更新的版本 %s。是否下载第三方构建？"
	if got := T(key); got == key {
		t.Fatal("第三方构建确认文案缺少英文翻译")
	}
	for _, k := range []string{"改用官方版本", "下载第三方构建", "第三方构建（非官方）"} {
		if T(k) == k {
			t.Fatalf("%q 缺少英文翻译", k)
		}
	}
}

// TestDesktopUnofficialReleasesURL 构建详情链接从 feed 推导为 GitHub Releases 页。
func TestDesktopUnofficialReleasesURL(t *testing.T) {
	want := "https://github.com/refyon/deepseek-harness/releases"
	if got := desktopUnofficialReleasesURL(defaultUnofficialDesktopFeed); got != want {
		t.Fatalf("releases url = %q, want %q", got, want)
	}
	if got := desktopUnofficialReleasesURL("https://example.com/feed.yml"); got != "https://example.com/feed.yml" {
		t.Fatalf("自建 feed 应回退自身地址，got %q", got)
	}
}

// TestDesktopUnofficialPlatformGate 只有 Intel Mac 查询第三方构建；
// Windows / Apple Silicon 仍走查询弹层，但只有官方候选。
func TestDesktopUnofficialPlatformGate(t *testing.T) {
	prevOS, prevArch, prevFeed := desktopHostGOOS, desktopHostGOARCH, desktopUnofficialFeedOverride
	t.Cleanup(func() {
		desktopHostGOOS, desktopHostGOARCH = prevOS, prevArch
		desktopUnofficialFeedOverride = prevFeed
	})
	desktopUnofficialFeedOverride = ""

	cases := []struct {
		goos, goarch string
		want         bool
	}{
		{"darwin", "amd64", true},
		{"darwin", "arm64", false},
		{"windows", "amd64", false},
		{"linux", "amd64", false},
	}
	for _, c := range cases {
		desktopHostGOOS, desktopHostGOARCH = c.goos, c.goarch
		if got := desktopUnofficialAvailable(); got != c.want {
			t.Fatalf("%s/%s: available=%v, want %v", c.goos, c.goarch, got, c.want)
		}
	}
	desktopHostGOOS, desktopHostGOARCH = "darwin", "amd64"
	desktopUnofficialFeedOverride = "off"
	if desktopUnofficialAvailable() {
		t.Fatal("配置 off 时第三方通道应关闭")
	}
}

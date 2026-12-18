package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestClassifyPluginSpec 依赖 spec → 来源分类（npm/github/file/tarball/unknown）与可否更新。
func TestClassifyPluginSpec(t *testing.T) {
	cases := []struct {
		spec    string
		source  string
		canUp   bool
		wantErr bool // reason 非空即视为断言不可更新原因存在
	}{
		{"^0.2.2", "npm", true, false},
		{"1.5.x", "npm", true, false},
		{"latest", "npm", true, false},
		{"*", "npm", true, false},
		{"~1.2", "npm", true, false},
		{"0.1.1-rc.2", "npm", true, false},
		{"@scope/pkg", "npm", true, false},
		{"github:refyon/restrict-discipline", "github", true, false},
		{"github:user/repo#main", "github", true, false},
		{"git+https://github.com/user/repo.git", "github", true, false},
		{"git+ssh://git@github.com:user/repo.git", "github", true, false},
		{"owner/repo", "github", true, false},
		{"file:./local-plugin", "file", false, true},
		{"file:D:/workspace/plugins/x", "file", false, true},
		{"link:../plugin", "file", false, true},
		{"https://example.com/pack-1.2.0.tgz", "tarball", false, true},
		{"https://example.com/pack.zip", "tarball", false, true},
		{"npm:real-pkg@^1.0.0", "npm", false, true},
		{"git+ssh://git@gitlab.com/team/x.git", "unknown", false, true},
		{"https://example.com/plain", "unknown", false, true},
		{"", "unknown", false, true},
	}
	for _, c := range cases {
		src, canUp, reason := classifyPluginSpec(c.spec)
		if src != c.source || canUp != c.canUp {
			t.Errorf("spec %q: got (%s, canUpdate=%v), want (%s, %v)", c.spec, src, canUp, c.source, c.canUp)
		}
		if c.wantErr && reason == "" {
			t.Errorf("spec %q: expected non-empty reason, got none", c.spec)
		}
		if !c.wantErr && reason != "" {
			t.Errorf("spec %q: unexpected reason %q", c.spec, reason)
		}
	}
}

// TestGithubSpecParts github spec 提取 owner/repo（忽略 #branch）。
func TestGithubSpecParts(t *testing.T) {
	cases := []struct {
		spec, owner, repo string
		ok                bool
	}{
		{"github:refyon/x", "refyon", "x", true},
		{"github:user/repo#dev", "user", "repo", true},
		{"git+https://github.com/user/repo.git", "user", "repo", true},
		{"git+ssh://git@github.com:user/repo.git#main", "user", "repo", true},
		{"owner/repo", "owner", "repo", true},
		{"file:x", "", "", false},
	}
	for _, c := range cases {
		o, r, ok := githubSpecParts(c.spec)
		if ok != c.ok || o != c.owner || r != c.repo {
			t.Errorf("spec %q: got (%s,%s,%v), want (%s,%s,%v)", c.spec, o, r, ok, c.owner, c.repo, c.ok)
		}
	}
}

// TestGetWithMirrorsNotVisibleOnlyFromDirect 「仓库不可见」只能由直连候选（唯一携带凭据的
// 通道）下结论：镜像的 404 只是这条通道没看到，据它引导 GitHub 授权会把「已授权但直连被
// 间歇阻断」变成反复授权却始终失败的循环（2026-09-14 本机实证）。
func TestGetWithMirrorsNotVisibleOnlyFromDirect(t *testing.T) {
	notFound := func() *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusNotFound)
		}))
	}
	var notVisible *githubNotVisibleError

	// 直连候选 404：判定为「对当前身份不可见」。
	direct := notFound()
	defer direct.Close()
	if _, err := getWithMirrors([]string{direct.URL}, time.Second); !errors.As(err, &notVisible) {
		t.Errorf("直连 404: err = %v, want githubNotVisibleError", err)
	}

	// 直连网络失败 + 镜像 404：只能是通道失败，不能给出身份判定。
	mirror := notFound()
	defer mirror.Close()
	_, err := getWithMirrors([]string{"http://127.0.0.1:1", mirror.URL}, 5*time.Second)
	if err == nil {
		t.Fatal("直连失败 + 镜像 404: err = nil, want error")
	}
	if errors.As(err, &notVisible) {
		t.Errorf("镜像 404 被误判为仓库不可见: %v", err)
	}
}

// TestGetWithMirrorsAuthRejectedFromDirect 直连候选带着凭据被 GitHub 拒绝（401）时，
// 结论必须保留给调用方引导重新授权：镜像候选的 404 只是通道失败，若让它覆盖，界面上
// 「凭据被拒」就会变成一句无从下手的「HTTP 404」（2026-10-08 复盘）。
func TestGetWithMirrorsAuthRejectedFromDirect(t *testing.T) {
	unauthorized := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer unauthorized.Close()
	notFound := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer notFound.Close()

	var rejected *githubAuthRejectedError
	var notVisible *githubNotVisibleError

	_, err := getWithMirrors([]string{unauthorized.URL, notFound.URL}, 5*time.Second)
	if !errors.As(err, &rejected) {
		t.Fatalf("直连 401 + 镜像 404: err = %v, want githubAuthRejectedError", err)
	}
	if errors.As(err, &notVisible) {
		t.Errorf("直连 401 被误判为仓库不可见: %v", err)
	}

	// 直连 403（凭据被拒的另一种形态）同样保留结论。
	forbidden := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer forbidden.Close()
	if _, err := getWithMirrors([]string{forbidden.URL, notFound.URL}, 5*time.Second); !errors.As(err, &notVisible) {
		t.Errorf("直连 403 + 镜像 404: err = %v, want githubNotVisibleError", err)
	}
}

// writeTestProfile 构造临时 DSH_HOME 下的命名 profile（含依赖声明与已装 node_modules 版本）。
func writeTestProfile(t *testing.T, home, profile string, deps map[string]string, versions map[string]string) {
	t.Helper()
	dir := filepath.Join(home, "profiles", profile)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	body := `{"name":"dsh-profile-` + profile + `","private":true,"dependencies":{`
	first := true
	for name, spec := range deps {
		if !first {
			body += ","
		}
		first = false
		b, _ := json.Marshal(name)
		s, _ := json.Marshal(spec)
		body += string(b) + ":" + string(s)
	}
	body += `}}`
	if err := os.WriteFile(filepath.Join(dir, "package.json"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	for name, ver := range versions {
		p := filepath.Join(dir, "node_modules", filepath.FromSlash(name))
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(p, "package.json"),
			[]byte(`{"name":"`+name+`","version":"`+ver+`"}`), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// TestPluginInstalledGitRef 已装 git 依赖的解析结果读取：pnpm 只把 commit 写进 lockfile /
// .modules.yaml（`pnpm add github:owner/repo#<sha>` 会把 package.json 的声明写回不带 commit 的
// git+https 形态，2026-10-16 实测），固定 commit 的同步记录要靠它判满足。
func TestPluginInstalledGitRef(t *testing.T) {
	const (
		name = "restrict-discipline"
		sha  = "e40c568e37e74aee638f10f926b06929a5c6b5f4"
	)
	lockBody := "lockfileVersion: '9.0'\n\n" +
		"importers:\n\n  .:\n    dependencies:\n      " + name + ":\n" +
		"        specifier: git+https://github.com/refyon/" + name + ".git\n" +
		"        version: git+https://github.com/refyon/" + name + ".git#" + sha + "\n\n" +
		"packages:\n\n" +
		"  " + name + "@git+https://github.com/refyon/" + name + ".git#" + sha + ":\n" +
		"    resolution: {commit: " + sha + ", repo: https://github.com/refyon/" + name + ".git, type: git}\n"

	t.Run("lockfile", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "pnpm-lock.yaml"), []byte(lockBody), 0o644); err != nil {
			t.Fatal(err)
		}
		repo, commit := pluginInstalledGitRef(dir, name)
		if repo != "refyon/"+name || commit != sha {
			t.Fatalf("lockfile 解析结果 = (%q, %q)，期望 (refyon/%s, %s)", repo, commit, name, sha)
		}
	})

	// pnpm 把 github: 依赖解析成 git+ssh://git@github.com/...（本机实测）：
	// 解析不到会装在目标 commit 却校验失败，同步应用整批回退。
	t.Run("lockfile-ssh", func(t *testing.T) {
		dir := t.TempDir()
		body := "packages:\n\n  " + name + "@git+ssh://git@github.com/refyon/" + name + ".git#" + sha + ":\n"
		if err := os.WriteFile(filepath.Join(dir, "pnpm-lock.yaml"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		repo, commit := pluginInstalledGitRef(dir, name)
		if repo != "refyon/"+name || commit != sha {
			t.Fatalf("ssh lockfile 解析结果 = (%q, %q)，期望 (refyon/%s, %s)", repo, commit, name, sha)
		}
	})

	t.Run("modules-yaml-兜底", func(t *testing.T) {
		dir := t.TempDir()
		nm := filepath.Join(dir, "node_modules")
		if err := os.MkdirAll(nm, 0o755); err != nil {
			t.Fatal(err)
		}
		body := `{"nodeLinker":"hoisted","hoistedLocations":{` +
			`"` + name + `@git+https://github.com/refyon/` + name + `.git#` + sha + `":["node_modules\\` + name + `"],` +
			`"unrelated@1.2.3":["node_modules\\unrelated"]}}`
		if err := os.WriteFile(filepath.Join(nm, ".modules.yaml"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		repo, commit := pluginInstalledGitRef(dir, name)
		if repo != "refyon/"+name || commit != sha {
			t.Fatalf(".modules.yaml 解析结果 = (%q, %q)，期望 (refyon/%s, %s)", repo, commit, name, sha)
		}
	})

	t.Run("无解析结果", func(t *testing.T) {
		if repo, commit := pluginInstalledGitRef(t.TempDir(), name); repo != "" || commit != "" {
			t.Fatalf("既无 lockfile 也无 .modules.yaml 时应返回空，实际 (%q, %q)", repo, commit)
		}
	})

	t.Run("分支名不算 commit", func(t *testing.T) {
		dir := t.TempDir()
		body := "packages:\n\n  " + name + "@git+https://github.com/refyon/" + name + ".git#main:\n"
		if err := os.WriteFile(filepath.Join(dir, "pnpm-lock.yaml"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		if repo, commit := pluginInstalledGitRef(dir, name); repo != "" || commit != "" {
			t.Fatalf("分支名不应被当成 commit，实际 (%q, %q)", repo, commit)
		}
	})

	t.Run("其它包不串味", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "pnpm-lock.yaml"), []byte(lockBody), 0o644); err != nil {
			t.Fatal(err)
		}
		if repo, commit := pluginInstalledGitRef(dir, "other-pkg"); repo != "" || commit != "" {
			t.Fatalf("别的包应读不到，实际 (%q, %q)", repo, commit)
		}
	})
}

// TestSplitGitPinSpec 记录的 spec → (仓库, 固定 commit)：只有 git 源 + 十六进制 ref 才算固定提交。
func TestSplitGitPinSpec(t *testing.T) {
	const sha = "41ad0c9873e578ab950ba9eb74539fc043df2852"
	cases := []struct {
		spec      string
		wantRepo  string
		wantPin   string
		expectPin bool
	}{
		{"github:refyon/dsh-ui-taste#" + sha, "refyon/dsh-ui-taste", sha, true},
		{"git+https://github.com/refyon/dsh-ui-taste.git#" + sha, "refyon/dsh-ui-taste", sha, true},
		{"github:refyon/dsh-ui-taste#41ad0c9", "refyon/dsh-ui-taste", "41ad0c9", true},
		{"github:refyon/dsh-ui-taste", "refyon/dsh-ui-taste", "", false},
		{"github:refyon/dsh-ui-taste#main", "", "", false},
		{"^1.2.3", "", "", false},
	}
	for _, c := range cases {
		repo, pin := splitGitPinSpec(c.spec)
		if !c.expectPin {
			if repo != "" || pin != "" {
				t.Fatalf("%s：不该判为固定 commit，实际 (%q, %q)", c.spec, repo, pin)
			}
			continue
		}
		if repo != c.wantRepo || pin != c.wantPin {
			t.Fatalf("%s：(%q, %q)，期望 (%q, %q)", c.spec, repo, pin, c.wantRepo, c.wantPin)
		}
	}
}

// TestBuildPluginRows 插件清单：来源分类、已装版本读取、官方包排除、多 profile 同名合并。
func TestBuildPluginRows(t *testing.T) {
	home := t.TempDir()
	t.Setenv("DSH_HOME", home)

	writeTestProfile(t, home, "web", map[string]string{
		"npm-a":                 "^1.2.3",
		"git-b":                 "github:user/repo-b",
		"file-c":                "file:/abs/path/c",
		"@deepseek-ai/dsh-base": "0.1.1", // 官方自带：应被排除
	}, map[string]string{
		"npm-a":  "1.2.3",
		"git-b":  "0.9.0",
		"file-c": "0.4.0",
	})
	// 多 profile 同 spec：web 与 default 都声明 npm-a
	writeTestProfile(t, home, "default", map[string]string{
		"npm-a": "^1.2.3",
	}, map[string]string{"npm-a": "1.2.3"})

	rows := buildPluginRows()
	if len(rows) != 3 {
		t.Fatalf("expected 3 user plugins (npm-a/git-b/file-c), got %d: %+v", len(rows), rows)
	}
	byName := map[string]PluginRow{}
	for _, r := range rows {
		byName[r.Name] = r
	}
	npmA := byName["npm-a"]
	if npmA.Source != "npm" || !npmA.CanUpdate {
		t.Errorf("npm-a: source/canUpdate wrong: %+v", npmA)
	}
	if npmA.Version != "1.2.3" {
		t.Errorf("npm-a version: got %q", npmA.Version)
	}
	if len(npmA.Locs) != 2 {
		t.Errorf("npm-a should merge 2 profiles, locs=%v", npmA.Locs)
	}
	if !strings.Contains(npmA.Profile, "default") || !strings.Contains(npmA.Profile, "web") {
		t.Errorf("npm-a profile label should list both: %q", npmA.Profile)
	}
	gitB := byName["git-b"]
	if gitB.Source != "github" || !gitB.CanUpdate || gitB.Spec != "github:user/repo-b" || gitB.Version != "0.9.0" {
		t.Errorf("git-b wrong: %+v", gitB)
	}
	fileC := byName["file-c"]
	if fileC.Source != "file" || fileC.CanUpdate || fileC.Reason == "" {
		t.Errorf("file-c should be non-updatable with reason: %+v", fileC)
	}
}

// TestSnapshotRestorePluginProfile 更新快照 → 模拟安装改动 → 回退还原（package.json 与 node_modules）。
func TestSnapshotRestorePluginProfile(t *testing.T) {
	dir := t.TempDir()
	pj := filepath.Join(dir, "package.json")
	lock := filepath.Join(dir, "pnpm-lock.yaml")
	origPj := `{"dependencies":{"npm-a":"^1.2.3"}}`
	if err := os.WriteFile(pj, []byte(origPj), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(lock, []byte("lockfileVersion: '9.0'"), 0o644); err != nil {
		t.Fatal(err)
	}
	nmFile := filepath.Join(dir, "node_modules", "npm-a", "index.js")
	if err := os.MkdirAll(filepath.Dir(nmFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(nmFile, []byte("// a"), 0o644); err != nil {
		t.Fatal(err)
	}

	if !snapshotPluginProfile(dir) {
		t.Fatal("snapshot should rename node_modules")
	}
	if _, err := os.Stat(nmFile); err == nil {
		t.Fatal("node_modules should be moved to .dshbak after snapshot")
	}
	// 模拟更新把 package.json 改掉、node_modules 重建
	if err := os.WriteFile(pj, []byte(`{"dependencies":{"npm-a":"^2.0.0"}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(nmFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(nmFile, []byte("// v2"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 失败回退：应还原 package.json 内容并移回原 node_modules
	restorePluginProfileSnapshot(dir, true)
	data, err := os.ReadFile(pj)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != origPj {
		t.Errorf("package.json not restored: %s", string(data))
	}
	if got, err := os.ReadFile(nmFile); err != nil || string(got) != "// a" {
		t.Errorf("node_modules not restored: %v %q", err, string(got))
	}

	// 成功后清理快照残留
	cleanupPluginProfileSnapshot(dir)
	for _, name := range []string{"package.json", "pnpm-lock.yaml"} {
		if _, err := os.Stat(filepath.Join(dir, name+".dshbak")); err == nil {
			t.Errorf("%s.dshbak should be cleaned", name)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "node_modules.dshbak")); err == nil {
		t.Error("node_modules.dshbak should be cleaned")
	}
}

// TestInstalledPluginVersionScoped scoped 包版本读取（node_modules/@scope/name）。
func TestInstalledPluginVersionScoped(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "node_modules", "@scope", "plug")
	if err := os.MkdirAll(p, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(p, "package.json"), []byte(`{"version":"v1.2.3"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := installedPluginVersion(dir, "@scope/plug"); got != "1.2.3" {
		t.Errorf("expected 1.2.3, got %q", got)
	}
	if got := installedPluginVersion(dir, "missing"); got != "" {
		t.Errorf("expected empty for missing pkg, got %q", got)
	}
}

// TestPluginUpdateArgs npm 钉精确版本 + 显式 registry；github 用 pnpm update 重解析。
func TestPluginUpdateArgs(t *testing.T) {
	// npm：必须携带精确目标版本与同源 registry（修复 @latest 元数据缓存漂移）
	args, err := pluginUpdateArgs(PluginRow{Name: "dsh-cost-meter", Source: "npm", Spec: "^1.7.6"},
		"1.7.10", "https://registry.npmjs.org")
	if err != nil {
		t.Fatalf("npm args err: %v", err)
	}
	joined := strings.Join(args, " ")
	if !strings.Contains(joined, "dsh-cost-meter@1.7.10") ||
		!strings.Contains(joined, "--registry https://registry.npmjs.org") ||
		strings.Contains(joined, "@latest") {
		t.Errorf("npm args should pin exact version + registry, got %v", args)
	}
	// npm 缺少目标版本应报错
	if _, err := pluginUpdateArgs(PluginRow{Name: "x", Source: "npm"}, "", ""); err == nil {
		t.Error("npm args without target should error")
	}
	// github：pnpm update 重解析（add 同 spec 会复用锁文件固定提交）
	args, err = pluginUpdateArgs(PluginRow{Name: "restrict-discipline", Source: "github", Spec: "github:refyon/restrict-discipline"},
		"0.6.2", "")
	if err != nil {
		t.Fatalf("github args err: %v", err)
	}
	if len(args) != 2 || args[0] != "update" || args[1] != "restrict-discipline" {
		t.Errorf("github args should be [update name], got %v", args)
	}
	// 不可更新来源应报错
	if _, err := pluginUpdateArgs(PluginRow{Name: "local", Source: "file", Reason: "本地"}, "", ""); err == nil {
		t.Error("file source args should error")
	}
}

// TestProfileDeclaresPlugin 删除后校验：package.json 是否仍声明该依赖。
func TestProfileDeclaresPlugin(t *testing.T) {
	home := t.TempDir()
	t.Setenv("DSH_HOME", home)
	writeTestProfile(t, home, "web", map[string]string{
		"npm-a": "^1.2.3",
		"git-b": "github:user/repo-b",
	}, map[string]string{
		"npm-a": "1.2.3",
		"git-b": "0.9.0",
	})
	dir := filepath.Join(home, "profiles", "web")

	// 声明中的依赖应被识别
	if !profileDeclaresPlugin(dir, "npm-a") || !profileDeclaresPlugin(dir, "git-b") {
		t.Errorf("declared deps should be reported")
	}
	// 未声明/官方包不命中
	if profileDeclaresPlugin(dir, "other") || profileDeclaresPlugin(dir, "@deepseek-ai/dsh-base") {
		t.Errorf("undeclared dep should not be reported")
	}
	// 目录缺 package.json → false（不误判为“仍声明”）
	if profileDeclaresPlugin(filepath.Join(home, "profiles", "missing"), "npm-a") {
		t.Errorf("missing profile should report false")
	}
}

// TestPluginProfileSnapshotRestoreRoundTrip 插件删除/更新用快照-回退（纯文件操作，离线可测）：
// 快照会把 node_modules 改名备份并备份清单文件；回退后三者恢复一致。
func TestPluginProfileSnapshotRestoreRoundTrip(t *testing.T) {
	home := t.TempDir()
	t.Setenv("DSH_HOME", home)
	writeTestProfile(t, home, "web", map[string]string{"npm-a": "^1.2.3"}, map[string]string{"npm-a": "1.2.3"})
	dir := filepath.Join(home, "profiles", "web")

	if had := snapshotPluginProfile(dir); !had {
		t.Fatal("snapshot should back up node_modules")
	}
	// 快照后：node_modules 已移走、package.json.dshbak 就位
	if _, err := os.Stat(filepath.Join(dir, "node_modules")); err == nil {
		t.Error("node_modules should be renamed away during snapshot")
	}
	if _, err := os.Stat(filepath.Join(dir, "package.json.dshbak")); err != nil {
		t.Errorf("snapshot should create package.json.dshbak, err=%v", err)
	}

	restorePluginProfileSnapshot(dir, true)
	if _, err := os.Stat(filepath.Join(dir, "node_modules", "npm-a")); err != nil {
		t.Errorf("node_modules should be restored, err=%v", err)
	}
	if profileDeclaresPlugin(dir, "npm-a") != true {
		t.Error("package.json should be restored with npm-a declared")
	}
}

// TestDecodeGithubContents GitHub API contents 响应的 base64 解码
// （含 \n 换行拆分容忍，以及缺失/非法响应报错）。
func TestDecodeGithubContents(t *testing.T) {
	// {"name":"x","version":"0.9.0"} 的 base64（40 字符，无填充）
	const b64 = "eyJuYW1lIjoieCIsInZlcnNpb24iOiIwLjkuMCJ9"
	got, err := decodeGithubContents([]byte(`{"name":"package.json","encoding":"base64","content":"` + b64 + `"}`))
	if err != nil {
		t.Fatalf("decode err: %v", err)
	}
	if !strings.Contains(string(got), `"version":"0.9.0"`) {
		t.Errorf("decoded content wrong: %s", got)
	}
	// content 带 JSON 转义换行（GitHub 行拆分的 base64）也应成功
	wrapped := `{"encoding":"base64","content":"` + strings.ReplaceAll(b64, "Ijoi", "Ijoi\\n") + `"}`
	if _, err := decodeGithubContents([]byte(wrapped)); err != nil {
		t.Errorf("wrapped base64 should decode: %v", err)
	}
	if _, err := decodeGithubContents([]byte(`{"encoding":"none","content":""}`)); err == nil {
		t.Error("missing base64 content should error")
	}
	if _, err := decodeGithubContents([]byte(`not json`)); err == nil {
		t.Error("non-json should error")
	}
}

// TestSupplyChainViolation 供应链策略失败识别（minimumReleaseAge 发布年龄校验）。
// 拦截对象可能是与本次更新无关的其它插件（lockfile 任一条目被拒整条命令即失败）——
// 调用方据此临时跳过校验重试（dsh-cost-meter@1.7.14 实证形态）。
func TestSupplyChainViolation(t *testing.T) {
	real := `✗ Lockfile failed supply-chain policy check (13 entries in 2s)
[ERR_PNPM_MINIMUM_RELEASE_AGE_VIOLATION] 1 lockfile entries failed verification:
  dsh-cost-meter@1.7.14 was published at 2026-09-08T06:09:08.540Z, within the minimumReleaseAge cutoff (2026-09-08T05:38:37.604Z)`
	if !supplyChainViolation(real) {
		t.Error("real pnpm supply-chain output should be detected")
	}
	cases := map[string]bool{
		"":                               false,
		"pnpm add done, added 1 package": false,
		"ERR_PNPM_NO_MATCHING_VERSION for foo@1.0.0":        false,
		"UM_RELEASE_AGE_VIOLATION umbrella":                 true,
		"error: package too fresh, minimum release age hit": true,
		"Progress: resolved 3, reused 1, downloaded 0":      false,
	}
	for in, want := range cases {
		if got := supplyChainViolation(in); got != want {
			t.Errorf("supplyChainViolation(%q) = %v, want %v", in, got, want)
		}
	}
}

// TestDisabledNames 禁用名单 → 连接文案（弹窗与 plugin:op:done 事件 reason 共用）。
func TestDisabledNames(t *testing.T) {
	got := disabledNames([]PluginRow{{Name: "dsh-cost-meter"}, {Name: "restrict-discipline"}})
	if got != "dsh-cost-meter、restrict-discipline" {
		t.Errorf("disabledNames = %q", got)
	}
	if s := disabledNames(nil); s != "" {
		t.Errorf("empty disabledNames = %q, want empty", s)
	}
}

// TestPickNpmLatest 官方与镜像 latest 并行查询结果择优：版本高者胜（新鲜度），
// 版本相同时取镜像（下载更快）。2026-09-24 实测镜像 310 Mbps vs 官方 14 Mbps。
func TestPickNpmLatest(t *testing.T) {
	cases := []struct {
		name  string
		cands []npmLatestCand
		wantV string
		wantR string
	}{
		{
			name: "镜像与官方同版本→取镜像",
			cands: []npmLatestCand{
				{ver: "1.7.10", registry: npmOfficialRegistry},
				{ver: "1.7.10", registry: npmMirrorRegistry},
			},
			wantV: "1.7.10", wantR: npmMirrorRegistry,
		},
		{
			name: "镜像滞后（官方更新）→取官方",
			cands: []npmLatestCand{
				{ver: "1.7.11", registry: npmOfficialRegistry},
				{ver: "1.7.10", registry: npmMirrorRegistry},
			},
			wantV: "1.7.11", wantR: npmOfficialRegistry,
		},
		{
			name: "仅镜像可用→取镜像",
			cands: []npmLatestCand{
				{},
				{ver: "0.2.2", registry: npmMirrorRegistry},
			},
			wantV: "0.2.2", wantR: npmMirrorRegistry,
		},
		{
			name:  "两个源都失败→空",
			cands: []npmLatestCand{{}, {}},
			wantV: "", wantR: "",
		},
	}
	for _, c := range cases {
		got := pickNpmLatest(c.cands)
		if got.ver != c.wantV || got.registry != c.wantR {
			t.Errorf("%s: pickNpmLatest = {%q,%q}, want {%q,%q}", c.name, got.ver, got.registry, c.wantV, c.wantR)
		}
	}
}

// TestParseGitHubCommitSHA 兼容单提交对象与提交列表两种响应（私有仓/固定 ref 走对象）。
func TestParseGitHubCommitSHA(t *testing.T) {
	cases := []struct {
		in   string
		want string
		ok   bool
	}{
		{`{"sha":"abc1234567"}`, "abc1234567", true},
		{`[{"sha":"def9876543"}]`, "def9876543", true},
		{`{"message":"Not Found"}`, "", false},
		{`[]`, "", false},
		{``, "", false},
	}
	for _, c := range cases {
		got, ok := parseGitHubCommitSHA([]byte(c.in))
		if got != c.want || ok != c.ok {
			t.Fatalf("parseGitHubCommitSHA(%q) = (%q,%v), want (%q,%v)", c.in, got, ok, c.want, c.ok)
		}
	}
}

// TestPluginUpdateArgsPinnedCommitAdvances 固定提交 spec 的更新必须前进到默认分支最新提交，
// 而不是在旧提交上重装（pnpm update 对 #<sha> 无效）。
func TestPluginUpdateArgsPinnedCommitAdvances(t *testing.T) {
	prevMirror, prevResolve, prevUsable := mirrorBase, resolveGitHubCommitFn, mirrorTarballUsableFn
	t.Cleanup(func() {
		mirrorBase, resolveGitHubCommitFn, mirrorTarballUsableFn = prevMirror, prevResolve, prevUsable
	})

	const sha = "119d387225dce0433a372352e23a4b38c1a7c913"
	resolveGitHubCommitFn = func(owner, repo, ref string) (string, error) {
		if owner != "refyon" || repo != "restrict-discipline" || ref != "" {
			t.Fatalf("更新固定提交应解析默认分支（ref 为空），got owner=%q repo=%q ref=%q", owner, repo, ref)
		}
		return sha, nil
	}
	pinned := PluginRow{
		Name:   "restrict-discipline",
		Source: "github",
		Spec:   "github:refyon/restrict-discipline#e40c568e37e74aee638f10f926b06929a5c6b5f4",
	}

	mirrorBase = ""
	args, err := pluginUpdateArgs(pinned, "2.2.1", "")
	if err != nil {
		t.Fatal(err)
	}
	if want := "add github:refyon/restrict-discipline#" + sha; strings.Join(args, " ") != want {
		t.Fatalf("pinned update args = %v, want %q", args, want)
	}

	mirrorBase = "https://m.example.com"
	mirrorTarballUsableFn = func(string) bool { return true }
	args, err = pluginUpdateArgs(pinned, "2.2.1", "")
	if err != nil {
		t.Fatal(err)
	}
	if want := "add https://m.example.com/p/refyon/restrict-discipline/tar.gz/" + sha; strings.Join(args, " ") != want {
		t.Fatalf("pinned update via mirror args = %v, want %q", args, want)
	}

	// 私有仓 /p/ 通道 401：回退 github: spec。
	mirrorTarballUsableFn = func(string) bool { return false }
	args, err = pluginUpdateArgs(pinned, "2.2.1", "")
	if err != nil {
		t.Fatal(err)
	}
	if want := "add github:refyon/restrict-discipline#" + sha; strings.Join(args, " ") != want {
		t.Fatalf("pinned update when mirror unauthorized args = %v, want %q", args, want)
	}

	// 解析失败（无凭据/网络）时退回无 ref 的 add，让 pnpm 重新解析默认分支。
	mirrorBase = ""
	resolveGitHubCommitFn = func(owner, repo, ref string) (string, error) {
		return "", errors.New("no auth")
	}
	args, err = pluginUpdateArgs(pinned, "2.2.1", "")
	if err != nil {
		t.Fatal(err)
	}
	if want := "add github:refyon/restrict-discipline"; strings.Join(args, " ") != want {
		t.Fatalf("pinned fallback args = %v, want %q", args, want)
	}
}

// TestPluginUpdateArgsGitHubBranchUnchanged 非固定 ref（分支/tag）仍走原有 update 语义。
func TestPluginUpdateArgsGitHubBranchUnchanged(t *testing.T) {
	prevMirror := mirrorBase
	t.Cleanup(func() { mirrorBase = prevMirror })
	mirrorBase = ""
	args, err := pluginUpdateArgs(PluginRow{
		Name:   "p",
		Source: "github",
		Spec:   "github:owner/repo#main",
	}, "1.0.0", "")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(args, " ") != "update p" {
		t.Fatalf("branch spec args = %v, want [update p]", args)
	}
}

// 已安装依赖被写成中转 tarball 固定旧提交时，中转不可用也必须用 GitHub 新提交重写依赖，
// 不能回退到对旧 tarball 无作用的 pnpm update。
func TestPluginUpdateArgsMirrorPinnedSpecFallsBackToLatestGitHubCommit(t *testing.T) {
	prevMirror, prevResolve, prevUsable := mirrorBase, resolveGitHubCommitFn, mirrorTarballUsableFn
	t.Cleanup(func() {
		mirrorBase, resolveGitHubCommitFn, mirrorTarballUsableFn = prevMirror, prevResolve, prevUsable
	})

	const oldSHA = "311e0b1088d13b452f3ec63a722706e2119011ff"
	const newSHA = "bc4e9235a6a4756b2fb1b4670296e2adb35fc2c0"
	mirrorBase = "https://m.example.com"
	resolveGitHubCommitFn = func(owner, repo, ref string) (string, error) {
		if owner != "refyon" || repo != "restrict-discipline" || ref != "" {
			t.Fatalf("应解析默认分支最新提交，got owner=%q repo=%q ref=%q", owner, repo, ref)
		}
		return newSHA, nil
	}
	mirrorTarballUsableFn = func(string) bool { return false }

	row := PluginRow{
		Name:   "restrict-discipline",
		Source: "github",
		Spec:   mirrorBase + "/p/refyon/restrict-discipline/tar.gz/" + oldSHA,
	}
	args, err := pluginUpdateArgs(row, "2.3.0", "")
	if err != nil {
		t.Fatal(err)
	}
	if want := "add github:refyon/restrict-discipline#" + newSHA; strings.Join(args, " ") != want {
		t.Fatalf("旧 tarball 更新参数 = %v, want %q", args, want)
	}
}

// TestMirrorTarballUsable 中转 tarball 探活：200/206 视为可用，401（MIRROR_TOKEN 加固）视为不可用。
func TestMirrorTarballUsable(t *testing.T) {
	cases := []struct {
		code int
		want bool
	}{
		{http.StatusOK, true},
		{http.StatusPartialContent, true},
		{http.StatusUnauthorized, false},
		{http.StatusNotFound, false},
	}
	for _, c := range cases {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(c.code)
			_, _ = w.Write([]byte("x"))
		}))
		got := mirrorTarballUsable(srv.URL + "/p/o/r/tar.gz/abc1234")
		srv.Close()
		if got != c.want {
			t.Fatalf("status %d: usable=%v, want %v", c.code, got, c.want)
		}
	}
}

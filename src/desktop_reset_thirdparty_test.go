package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseThirdPartyReleases(t *testing.T) {
	body := `[
  {"tag_name":"unofficial-dsh-v0.2.3-alpha.4","assets":[
    {"name":"deepseek-harness-0.2.3-alpha.4-mac-x64-unsigned.dmg","size":305710045,"browser_download_url":"https://github.com/refyon/deepseek-harness/releases/download/unofficial-dsh-v0.2.3-alpha.4/a.dmg"},
    {"name":"unofficial-mac-x64.yml","size":589,"browser_download_url":"https://github.com/refyon/deepseek-harness/releases/download/unofficial-dsh-v0.2.3-alpha.4/feed.yml"}]},
  {"tag_name":"unofficial-dsh-v0.2.2-rc.5","assets":[
    {"name":"deepseek-harness-0.2.2-rc.5-mac-x64-unsigned.dmg","size":305000000,"browser_download_url":"https://github.com/refyon/deepseek-harness/releases/download/unofficial-dsh-v0.2.2-rc.5/b.dmg"}]},
  {"tag_name":"unofficial-dsh-v0.2.1-rc.4","draft":true,"assets":[
    {"name":"deepseek-harness-0.2.1-rc.4-mac-x64-unsigned.dmg","size":1,"browser_download_url":"https://example.com/c.dmg"}]},
  {"tag_name":"unofficial-dsh-v0.2.0-rc.3","assets":[
    {"name":"some-other.dmg","size":1,"browser_download_url":"https://example.com/d.dmg"}]},
  {"tag_name":"dsh-v0.2.4-alpha.1","assets":[
    {"name":"deepseek-harness-0.2.4-alpha.1-mac-x64-unsigned.dmg","size":1,"browser_download_url":"https://example.com/e.dmg"}]}
]`
	rels, err := parseThirdPartyReleases([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	if len(rels) != 2 {
		t.Fatalf("want 2 usable releases, got %d: %+v", len(rels), rels)
	}
	if rels[0].Version != "0.2.3-alpha.4" || rels[1].Version != "0.2.2-rc.5" {
		t.Fatalf("releases should be sorted newest first, got %q, %q", rels[0].Version, rels[1].Version)
	}
	if !strings.HasSuffix(rels[0].DMGURL, "/unofficial-dsh-v0.2.3-alpha.4/a.dmg") || !strings.HasSuffix(rels[0].FeedURL, "/feed.yml") {
		t.Fatalf("unexpected urls: %+v", rels[0])
	}
	if _, err := parseThirdPartyReleases([]byte("{")); err == nil {
		t.Fatal("invalid JSON should fail")
	}
}

func TestThirdPartyVersionFromTag(t *testing.T) {
	cases := []struct {
		tag  string
		want string
		ok   bool
	}{
		{"unofficial-dsh-v0.2.3-alpha.4", "0.2.3-alpha.4", true},
		{"unofficial-dsh-v0.2.2-rc.5", "0.2.2-rc.5", true},
		{"dsh-v0.2.3-alpha.4", "", false},
		{"unofficial-dsh-v", "", false},
		{"unofficial-dsh-v../evil", "", false},
	}
	for _, c := range cases {
		got, ok := thirdPartyVersionFromTag(c.tag)
		if got != c.want || ok != c.ok {
			t.Fatalf("thirdPartyVersionFromTag(%q) = (%q,%v), want (%q,%v)", c.tag, got, ok, c.want, c.ok)
		}
	}
}

func TestParseThirdPartyInstallerName(t *testing.T) {
	cases := []struct {
		name string
		want string
		ok   bool
	}{
		{"deepseek-harness-0.2.3-alpha.4-mac-x64-unsigned.dmg", "0.2.3-alpha.4", true},
		{"/tmp/deepseek-harness-0.2.2-rc.5-mac-x64-unsigned.dmg", "0.2.2-rc.5", true},
		{"deepseek-harness-0.2.3-alpha.4-mac-x64.dmg", "", false},
		{"deepseek-harness--mac-x64-unsigned.dmg", "", false},
		{"other-0.2.3-alpha.4-mac-x64-unsigned.dmg", "", false},
	}
	for _, c := range cases {
		got, ok := parseThirdPartyInstallerName(c.name)
		if got != c.want || ok != c.ok {
			t.Fatalf("parseThirdPartyInstallerName(%q) = (%q,%v), want (%q,%v)", c.name, got, ok, c.want, c.ok)
		}
	}
}

func TestValidateThirdPartyInstaller(t *testing.T) {
	oldMin := desktopInstallerMinSize
	desktopInstallerMinSize = 1
	t.Cleanup(func() { desktopInstallerMinSize = oldMin })

	dir := t.TempDir()
	good := filepath.Join(dir, "deepseek-harness-0.2.3-alpha.4-mac-x64-unsigned.dmg")
	if err := os.WriteFile(good, []byte("xx"), 0o644); err != nil {
		t.Fatal(err)
	}
	ins, err := validateThirdPartyInstaller(good, "picked")
	if err != nil {
		t.Fatalf("valid installer rejected: %v", err)
	}
	if ins.Version != "0.2.3-alpha.4" || ins.FileName != filepath.Base(good) || ins.Source != "picked" {
		t.Fatalf("unexpected installer: %+v", ins)
	}

	bad := filepath.Join(dir, "deepseek-harness-0.2.3-alpha.4-mac-x64.dmg")
	if err := os.WriteFile(bad, []byte("xx"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := validateThirdPartyInstaller(bad, "picked"); err == nil {
		t.Fatal("official-style filename should be rejected")
	}

	desktopInstallerMinSize = 10
	if _, err := validateThirdPartyInstaller(good, "picked"); err == nil {
		t.Fatal("too-small file should be rejected")
	}
}

func TestMergeDesktopResetOptions(t *testing.T) {
	base := []ResetVersionOption{{Version: "0.2.1-rc.4"}}
	extra := []ResetVersionOption{
		{Version: "0.2.3-alpha.4", Prerelease: true, ThirdParty: true},
		{Version: "0.2.1-rc.4", ThirdParty: true}, // 与官方重复：保留先出现的官方项
	}
	merged := mergeDesktopResetOptions(base, extra)
	if len(merged) != 2 {
		t.Fatalf("want 2 merged options, got %d: %+v", len(merged), merged)
	}
	if merged[0].Version != "0.2.3-alpha.4" || !merged[0].ThirdParty {
		t.Fatalf("newest third-party option should come first: %+v", merged)
	}
	if merged[1].Version != "0.2.1-rc.4" || merged[1].ThirdParty {
		t.Fatalf("duplicate version should keep the official entry: %+v", merged)
	}
	if !hasResetOption(merged, "0.2.1-rc.4") || hasResetOption(merged, "9.9.9") {
		t.Fatal("hasResetOption mismatch")
	}
}

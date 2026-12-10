//go:build darwin

package main

import "testing"

func TestDesktopAppBundlePath(t *testing.T) {
	info := desktopAppInfo{Exe: "/Applications/DeepSeek Harness.app/Contents/MacOS/DeepSeek Harness"}
	if got := desktopAppBundlePath(info); got != "/Applications/DeepSeek Harness.app" {
		t.Fatalf("bundle path = %q", got)
	}
	if got := desktopAppProcessPattern(info); got != "/Applications/DeepSeek Harness.app/Contents/" {
		t.Fatalf("process pattern = %q", got)
	}
	if got := desktopAppBundlePath(desktopAppInfo{}); got != "" {
		t.Fatalf("empty exe bundle path = %q", got)
	}
}

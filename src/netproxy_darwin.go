//go:build darwin

package main

import (
	"context"
	"net"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

const scutilProxyTimeout = 2 * time.Second

// readSystemProxy 读取 macOS 系统代理（scutil --proxy）。此前非 Windows 平台一律返回
// 「无系统代理」，导致托盘下载绕过用户已开启的代理，直连 GitHub 慢/卡住。
func readSystemProxy() (systemProxyConfig, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), scutilProxyTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, "scutil", "--proxy").Output()
	if err != nil {
		return systemProxyConfig{}, false
	}
	return parseScutilProxy(string(out))
}

// parseScutilProxy 解析 scutil --proxy 的字典输出；纯函数便于单测。
func parseScutilProxy(text string) (systemProxyConfig, bool) {
	vals := map[string]string{}
	var bypass []string
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "<dictionary>") || line == "}" {
			continue
		}
		if idx := strings.Index(line, " : "); idx >= 0 {
			key := strings.TrimSpace(line[:idx])
			val := strings.TrimSpace(line[idx+3:])
			if _, err := strconv.Atoi(key); err == nil {
				bypass = append(bypass, val) // ExceptionsList 数组项：0 : localhost
				continue
			}
			vals[key] = val
			continue
		}
		if idx := strings.Index(line, ":"); idx >= 0 {
			vals[strings.TrimSpace(line[:idx])] = strings.TrimSpace(line[idx+1:])
		}
	}

	endpoint := func(enableKey, hostKey, portKey string) string {
		if vals[enableKey] != "1" || vals[hostKey] == "" || vals[portKey] == "" {
			return ""
		}
		return net.JoinHostPort(vals[hostKey], vals[portKey])
	}
	cfg := systemProxyConfig{
		HTTP:   endpoint("HTTPEnable", "HTTPProxy", "HTTPPort"),
		HTTPS:  endpoint("HTTPSEnable", "HTTPSProxy", "HTTPSPort"),
		Bypass: bypass,
	}
	if cfg.HTTP == "" && cfg.HTTPS == "" {
		if vals["SOCKSEnable"] == "1" && vals["SOCKSProxy"] != "" && vals["SOCKSPort"] != "" {
			socks := "socks5://" + net.JoinHostPort(vals["SOCKSProxy"], vals["SOCKSPort"])
			cfg.HTTP, cfg.HTTPS = socks, socks
		}
	}
	return cfg, cfg.HTTP != "" || cfg.HTTPS != ""
}

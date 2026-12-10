//go:build darwin

package main

import "testing"

func TestParseScutilProxy(t *testing.T) {
	text := `<dictionary> {
  ExceptionsList : <array> {
    0 : localhost
    1 : 127.0.0.0/8
    2 : ::1
  }
  FTPPassive : 1
  HTTPEnable : 1
  HTTPPort : 10808
  HTTPProxy : 127.0.0.1
  HTTPSEnable : 1
  HTTPSPort : 10808
  HTTPSProxy : 127.0.0.1
  SOCKSEnable : 1
  SOCKSPort : 10808
  SOCKSProxy : 127.0.0.1
}`
	cfg, ok := parseScutilProxy(text)
	if !ok {
		t.Fatal("proxy should be detected")
	}
	if cfg.HTTP != "127.0.0.1:10808" || cfg.HTTPS != "127.0.0.1:10808" {
		t.Fatalf("unexpected endpoints: %+v", cfg)
	}
	if len(cfg.Bypass) == 0 || cfg.Bypass[0] != "localhost" {
		t.Fatalf("bypass list should be parsed: %+v", cfg.Bypass)
	}
}

func TestParseScutilProxyDisabled(t *testing.T) {
	text := `<dictionary> {
  HTTPEnable : 0
  HTTPSEnable : 0
  SOCKSEnable : 0
}`
	if _, ok := parseScutilProxy(text); ok {
		t.Fatal("disabled proxy should not be detected")
	}
}

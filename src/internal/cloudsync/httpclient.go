package cloudsync

import (
	"net/http"
	"time"
)

// newHTTPClient 带连接池调优的 HTTP 客户端。
//
// 两个要点：
//  1. 以 http.DefaultTransport 为模板 Clone，**继承上层装好的代理判定**（托盘会把 config.json 的
//     proxy / 环境变量 / Windows 系统代理统一挂到 DefaultTransport 上）。自己新建 Transport 会把这层
//     丢掉——自建 Transport 时云同步会绕过托盘已配置的代理，国内直连 graph.microsoft.com 反而更慢。
//  2. Go 默认每主机只有 2 个空闲连接，而同步会同时开 5 路上传 + 6+ 路日志段下载，超出即关连接，
//     下次请求重新 TCP+TLS 握手。把空闲连接提到并发上限之上，整轮复用同几条连接。
func newHTTPClient(timeout time.Duration) *http.Client {
	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok || base == nil {
		base = &http.Transport{Proxy: http.ProxyFromEnvironment}
	}
	tr := base.Clone()
	tr.MaxIdleConns = 64
	tr.MaxIdleConnsPerHost = 16
	tr.IdleConnTimeout = 90 * time.Second
	tr.TLSHandshakeTimeout = 15 * time.Second
	tr.ForceAttemptHTTP2 = true
	return &http.Client{Timeout: timeout, Transport: countingTransport{base: tr}}
}

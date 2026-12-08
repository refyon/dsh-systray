package cloudsync

import (
	"net/http"
	"time"
)

// newHTTPClient 带连接池调优的 HTTP 客户端。
//
// Go 默认 Transport 的 MaxIdleConnsPerHost 只有 2，而同步会同时开 5 路上传 + 6 路上日志段下载 +
// 若干下载，超出的连接用完即关：每次请求都要重新 TCP + TLS 握手，在 OneDrive 上表现为「单文件
// 很快、整批很慢」。把空闲连接数提到并发上限之上，整轮同步复用同几条连接。
func newHTTPClient(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			MaxIdleConns:          64,
			MaxIdleConnsPerHost:   16,
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   15 * time.Second,
			ExpectContinueTimeout: 1 * time.Second,
			ForceAttemptHTTP2:     true,
		},
	}
}

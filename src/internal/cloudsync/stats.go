package cloudsync

import (
	"net/http"
	"sync/atomic"
	"time"
)

// 出网请求计数：给「一轮同步花在这些请求上多久」提供可验收的数字。
//
// 这些后端的主要成本是「请求数 × RTT」而不是带宽（实测：单请求约 2s、10 路并发吞吐仅约 3.3 req/s），
// 所以每轮同步打印请求数/平均 RTT 比打印字节数更有诊断价值。
var (
	httpReqCount atomic.Int64
	httpReqNanos atomic.Int64
)

// HTTPStats 自上次 ResetHTTPStats 以来的出网请求数与平均耗时。
type HTTPStats struct {
	Requests int64
	AvgRTT   time.Duration
}

// countingTransport 统计每一次 HTTP 往返（含上传分块、下载、日志段），不改动请求本身。
type countingTransport struct {
	base http.RoundTripper
}

func (t countingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	start := time.Now()
	resp, err := t.base.RoundTrip(req)
	httpReqCount.Add(1)
	httpReqNanos.Add(time.Since(start).Nanoseconds())
	return resp, err
}

// ResetHTTPStats 清零计数（一轮同步开始时调用）。
func ResetHTTPStats() {
	httpReqCount.Store(0)
	httpReqNanos.Store(0)
}

// ReadHTTPStats 读取当前计数（一轮同步结束时调用）。
func ReadHTTPStats() HTTPStats {
	n := httpReqCount.Load()
	stats := HTTPStats{Requests: n}
	if n > 0 {
		stats.AvgRTT = time.Duration(httpReqNanos.Load() / n)
	}
	return stats
}

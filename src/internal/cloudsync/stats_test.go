package cloudsync

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

// TestHTTPStatsCountsRequests countingTransport 要统计到每一次 HTTP 往返（上传/下载/日志段都算），
// 这是「请求数 × RTT」诊断的基础。
func TestHTTPStatsCountsRequests(t *testing.T) {
	ResetHTTPStats()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()

	client := &http.Client{Transport: countingTransport{base: http.DefaultTransport}}
	for i := 0; i < 3; i++ {
		resp, err := client.Get(srv.URL)
		if err != nil {
			t.Fatalf("GET: %v", err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}
	st := ReadHTTPStats()
	if st.Requests != 3 {
		t.Fatalf("请求计数 = %d，期望 3", st.Requests)
	}
	if st.AvgRTT < 0 {
		t.Fatalf("平均耗时异常：%v", st.AvgRTT)
	}
	ResetHTTPStats()
	if n := ReadHTTPStats().Requests; n != 0 {
		t.Fatalf("重置后应为 0，实际 %d", n)
	}
}

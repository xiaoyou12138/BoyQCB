package core

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestPreviewScanBudgetReturnsPartial 锁定「同步预览不会无限解析」：
// 源站很慢、预筛不成立时，Preview 必须在预算附近返回，而不是把整片逐块解码跑完。
func TestPreviewScanBudgetReturnsPartial(t *testing.T) {
	if testing.Short() {
		t.Skip("慢源站夹具")
	}
	const blocks = 40
	const segPerBlock = 2
	var lines []string
	lines = append(lines, "#EXTM3U", "#EXT-X-VERSION:3", "#EXT-X-TARGETDURATION:8")
	for b := 0; b < blocks; b++ {
		lines = append(lines, "#EXT-X-DISCONTINUITY")
		for k := 0; k < segPerBlock; k++ {
			lines = append(lines, "#EXTINF:4.000,", fmt.Sprintf("/s/%d_%d.ts", b, k))
		}
	}
	lines = append(lines, "#EXT-X-ENDLIST")
	pl := strings.Join(lines, "\n") + "\n"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/index.m3u8" {
			_, _ = w.Write([]byte(pl))
			return
		}
		// 段请求一律 403：预筛拿不到签名 → 只能走全量扫描；同时请求本身按 300ms 计费。
		time.Sleep(300 * time.Millisecond)
		http.Error(w, "forbidden", http.StatusForbidden)
	}))
	defer srv.Close()

	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	p := &Parser{
		Client: srv.Client(), UA: "budget", Timeout: 5 * time.Second,
		Settings: &Settings{}, AdsLib: &AdsLib{},
		Cache: &Cache{Dir: t.TempDir(), TTL: time.Hour},
	}
	p.Sites = []Site{{
		ID: "slow", Name: "slow", ParseType: "duration", URLPrefixes: []string{u.Host},
		CacheSubdir: "slow", IndexMode: "single", DetectMode: "hash", Enabled: true, Sort: 1,
		AdTemplates: []AdTemplate{asyncScanTestTemplate()},
	}}
	start := time.Now()
	res := p.Preview(srv.URL+"/index.m3u8", "slow")
	elapsed := time.Since(start)
	if res == nil || !res.Ok {
		t.Fatalf("Preview 失败: %+v", res)
	}
	// 预算 10s；给 6s 余量（批内并行 + 调度抖动），但必须远小于「40 块全扫完」的 12s+。
	if elapsed > previewScanBudget+6*time.Second {
		t.Fatalf("Preview 耗时 %v，超过预算上限", elapsed)
	}
	if res.TotalSegs != blocks*segPerBlock {
		t.Fatalf("total_segs=%d want %d", res.TotalSegs, blocks*segPerBlock)
	}
	// 慢源站全部 403：不应产生任何裁剪/删除，且页面必须有结果可看（Ok=true）。
	if res.TrimmedSegs != 0 || res.AdsSegs != 0 {
		t.Fatalf("403 源站不应产生广告结论: trimmed=%d ads=%d", res.TrimmedSegs, res.AdsSegs)
	}
	_ = strconv.Itoa(blocks)
}

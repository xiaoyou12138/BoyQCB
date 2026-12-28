package core

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const asyncScanTestPlaylist = `#EXTM3U
#EXT-X-VERSION:3
#EXT-X-TARGETDURATION:10
#EXT-X-MEDIA-SEQUENCE:0
#EXTINF:10.0,
seg1.ts
#EXT-X-DISCONTINUITY
#EXTINF:10.0,
seg2.ts
#EXT-X-ENDLIST
`

func asyncScanTestParser(t *testing.T, srv *httptest.Server, tpl AdTemplate) *Parser {
	t.Helper()
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	p := &Parser{
		Client: srv.Client(), UA: "async-test", Timeout: 5 * time.Second,
		Settings: &Settings{}, AdsLib: &AdsLib{},
		Cache: &Cache{Dir: t.TempDir(), TTL: time.Hour},
	}
	p.Sites = []Site{{
		ID: "async", Name: "async", ParseType: "duration", URLPrefixes: []string{u.Host},
		CacheSubdir: "async", IndexMode: "single", DetectMode: "hash",
		Enabled: true, Sort: 1, AdTemplates: []AdTemplate{tpl},
	}}
	return p
}

func asyncScanTestTemplate() AdTemplate {
	return AdTemplate{
		ID: "tpl_async_test", Version: 1, Width: templateThumbW, Height: templateThumbH,
		FrameCount: 5, FPS: 25, Duration: 0.2,
		Samples: []TemplateSample{{Time: 0, Thumb: make([]byte, templateThumbW*templateThumbH)}},
	}
}

// TestAsyncRangeScanColdPathAndPersist 锁定新契约：/api/clean 的冷路径只入队后台扫描，
// 不在请求里抓取/解码 TS；后台完成后写 scans/<key>.json 并原子重建净化缓存。
func TestAsyncRangeScanColdPathAndPersist(t *testing.T) {
	var tsRequests atomic.Int32
	arrived := make(chan struct{}, 1)
	gate := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/film.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = w.Write([]byte(asyncScanTestPlaylist))
		case strings.HasSuffix(r.URL.Path, ".ts"):
			// 只统计真正的下载（GET）：块内容缓存会先发 HEAD 探内容签名，那不算下载。
			if r.Method != http.MethodHead {
				tsRequests.Add(1)
			}
			select {
			case arrived <- struct{}{}:
			default:
			}
			if r.Method == http.MethodHead {
				// 给 ETag：否则会退到「Range 取前 64KB」的内容签名，那会产生额外的 GET，
				// 让「下载次数」这个断言失真。
				w.Header().Set("ETag", "\"seg-"+r.URL.Path+"\"")
				w.Header().Set("Content-Length", "65536")
				w.WriteHeader(http.StatusOK)
				return
			}
			// 故意卡住后台抓取：如果冷路径仍在同步扫描，Clean 会在这里被拖住。
			<-gate
			http.Error(w, "blocked by test", http.StatusBadGateway)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	p := asyncScanTestParser(t, srv, asyncScanTestTemplate())
	link := srv.URL + "/film.m3u8"
	key := CacheKeyForSite(link, &p.Sites[0])
	scanKey := rangeScanKey(link, asyncScanTestPlaylist, &p.Sites[0])

	type cleanOut struct {
		res *Res
		det *ParseDetail
	}
	done := make(chan cleanOut, 1)
	started := time.Now()
	go func() {
		res, det := p.Clean(link, "http://local/clean")
		done <- cleanOut{res: res, det: det}
	}()
	var out cleanOut
	select {
	case out = <-done:
	case <-time.After(3 * time.Second):
		close(gate)
		t.Fatal("冷 /api/clean 被后台 TS 抓取阻塞，扫描没有移出同步路径")
	}
	elapsed := time.Since(started)
	if out.res == nil || out.res.Code != 200 || out.det == nil {
		t.Fatalf("冷 Clean 返回异常: res=%+v det=%+v", out.res, out.det)
	}
	if !strings.Contains(out.res.Msg, "后台识别中") {
		t.Fatalf("冷 Clean 应明确告知后台识别中，实际 msg=%q", out.res.Msg)
	}
	if elapsed > time.Second {
		t.Fatalf("冷 Clean 耗时 %v，应在后台抓取被卡住时仍快速返回", elapsed)
	}
	initial, err := os.ReadFile(p.Cache.Path("async", key))
	if err != nil {
		t.Fatalf("读取首次净化缓存: %v", err)
	}
	if !strings.Contains(string(initial), "seg1.ts") || !strings.Contains(string(initial), "seg2.ts") {
		t.Fatalf("首次返回应保留旧的整段结果，等后台升级:\n%s", initial)
	}

	select {
	case <-arrived:
	case <-time.After(3 * time.Second):
		close(gate)
		t.Fatal("冷 Clean 返回后没有启动后台 TS 抓取")
	}
	if got := tsRequests.Load(); got == 0 {
		t.Fatal("后台扫描没有发出 TS 请求")
	}
	close(gate)

	deadline := time.Now().Add(10 * time.Second)
	var rec *rangeScanRecord
	for time.Now().Before(deadline) {
		if r, ok := p.loadRangeScan("async", scanKey); ok {
			rec = r
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if rec == nil {
		t.Fatal("后台扫描完成后没有落盘 scans/<key>.json")
	}
	if len(rec.FallbackDrops) != 2 || len(rec.Errors) == 0 {
		t.Fatalf("抓取失败应保守整块丢弃并记录错误: drops=%v errors=%v", rec.FallbackDrops, rec.Errors)
	}

	updated := false
	for time.Now().Before(deadline) {
		b, rerr := os.ReadFile(p.Cache.Path("async", key))
		if rerr == nil && !strings.Contains(string(b), "seg1.ts") && !strings.Contains(string(b), "seg2.ts") {
			updated = true
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !updated {
		b, _ := os.ReadFile(p.Cache.Path("async", key))
		t.Fatalf("后台扫描完成后未重建净化缓存，当前内容:\n%s", b)
	}

	res2, det2 := p.Clean(link, "http://local/clean")
	if res2 == nil || res2.Code != 200 || det2 == nil || !det2.FromCache {
		t.Fatalf("重建后再次请求应直接命中缓存: res=%+v det=%+v", res2, det2)
	}
	if strings.Contains(res2.Msg, "后台识别中") {
		t.Fatalf("缓存已升级为扫描结果，不应再提示后台识别: %q", res2.Msg)
	}
	if got := tsRequests.Load(); got != 2 {
		// 两个候选块各抓一段；缓存命中后不应再增加后台请求。
		t.Fatalf("TS 请求次数=%d，期望仅后台两个候选块各一次", got)
	}
}

// TestPreviewConsumesPersistedScan 验证人工预览页会复用已落盘的段内结果，
// 且不会在已有结果时再次触发同步抓取/解码。
func TestPreviewConsumesPersistedScan(t *testing.T) {
	var tsRequests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/film.m3u8" {
			_, _ = w.Write([]byte(asyncScanTestPlaylist))
			return
		}
		if strings.HasSuffix(r.URL.Path, ".ts") {
			tsRequests.Add(1)
		}
		http.Error(w, "unexpected media request", http.StatusBadGateway)
	}))
	defer srv.Close()

	p := asyncScanTestParser(t, srv, asyncScanTestTemplate())
	link := srv.URL + "/film.m3u8"
	site := &p.Sites[0]
	scanKey := rangeScanKey(link, asyncScanTestPlaylist, site)
	p.saveRangeScanResult("async", link, scanKey, &RangeDetectResult{
		Trims: map[int]SegmentTrim{
			2: newSegmentTrim(2, srv.URL+"/seg2.ts", 0, 50, 100, 25),
		},
		RangeHits:   []SegmentRange{{Index: 2, Start: 0, End: 2, Kind: MarkAd}},
		TemplateIDs: []string{site.AdTemplates[0].ID},
	})

	got := p.Preview(link, "async")
	if got == nil || !got.Ok {
		t.Fatalf("Preview 失败: %+v", got)
	}
	if got.TrimmedSegs != 1 || len(got.AdRanges) != 1 || got.AdRanges[0].Index != 2 {
		t.Fatalf("Preview 没有套用已落盘的段内结果: trimmed=%d ranges=%+v", got.TrimmedSegs, got.AdRanges)
	}
	if n := tsRequests.Load(); n != 0 {
		t.Fatalf("已有扫描结果时 Preview 不应再抓 TS，实际 %d 次", n)
	}
}

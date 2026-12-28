package core

import (
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestShortDiscBlocks(t *testing.T) {
	segs := []Segment{
		{Idx: 1, Dur: 4, Disc: false},
		{Idx: 2, Dur: 13, Disc: true},
		{Idx: 3, Dur: 17, Disc: false},
		{Idx: 4, Dur: 500, Disc: true},
		{Idx: 5, Dur: 4, Disc: false},
	}
	got := shortDiscBlocks(segs, 120)
	if len(got) != 2 || got[0].Start != 0 || got[0].End != 0 || got[1].Start != 1 || got[1].End != 2 {
		t.Fatalf("shortDiscBlocks = %+v，期望返回短首块和 [1,2] 的 30 秒块", got)
	}
}

func TestMatchAdTemplateSynthetic(t *testing.T) {
	n := templateThumbW * templateThumbH
	base := make([]byte, n*40)
	for i := range base {
		base[i] = 50
	}
	tf := make([]byte, n*4)
	for f := 0; f < 4; f++ {
		for i := 0; i < n; i++ {
			tf[f*n+i] = byte(10 + f*40 + i%37)
		}
	}
	// 在候选流的第 9 帧注入一个与模板完全相同的 4 帧片段。
	copy(base[9*n:13*n], tf)
	tpl := &AdTemplate{
		ID: "unit", Width: templateThumbW, Height: templateThumbH, FrameCount: 4, FPS: 25, Duration: 0.16,
		Samples: []TemplateSample{{Time: 0, Thumb: tf[0:n]}, {Time: 0.12, Thumb: tf[3*n : 4*n]}},
	}
	start, score, ok := MatchAdTemplate(tpl, base, 40, 25)
	if !ok || start != 9 || score != 0 {
		t.Fatalf("MatchAdTemplate = start=%d score=%v ok=%v，期望 9/0/true", start, score, ok)
	}
}

func TestCacheKeyForSiteTracksTemplate(t *testing.T) {
	site := &Site{ID: "s1", CacheSubdir: "s1", DetectMode: "sequence"}
	plain := CacheKeyForSite("http://example/a.m3u8", site)
	if plain != CacheKey("http://example/a.m3u8") {
		t.Fatalf("无模板站点不应改变旧缓存键")
	}
	site.AdTemplates = []AdTemplate{{ID: "tpl_x", Duration: 1, Version: 1}}
	k1 := CacheKeyForSite("http://example/a.m3u8", site)
	site.AdTemplates[0].ID = "tpl_y"
	k2 := CacheKeyForSite("http://example/a.m3u8", site)
	if k1 == k2 || k1 == plain {
		t.Fatalf("模板变化必须使净化缓存失效: plain=%s k1=%s k2=%s", plain, k1, k2)
	}
}

// cueblock 站点的净化缓存键必须带 cue 配置与定界算法版本：
// 否则升级到新定界规则后仍会命中上一版「裁掉正片」的旧净化列表。
func TestCacheKeyForSiteTracksCueConfig(t *testing.T) {
	site := &Site{ID: "xg", CacheSubdir: "XG", DetectMode: "cueblock",
		CueSeconds: []float64{600, 1820}, CueWindow: 8, CueMaxBlockSec: 35, CueMaxBlockSegs: 5}
	k0 := CacheKeyForSite("http://example/a.m3u8", site)
	if k0 == CacheKey("http://example/a.m3u8") {
		t.Fatalf("cueblock 站点不能沿用无指纹的旧缓存键")
	}
	site2 := *site
	site2.CueSeconds = []float64{600, 1800}
	if k1 := CacheKeyForSite("http://example/a.m3u8", &site2); k1 == k0 {
		t.Fatalf("cue 配置变化必须使缓存失效")
	}
	if k2 := CacheKeyForSite("http://example/a.m3u8", site); k2 != k0 {
		t.Fatalf("同一配置应稳定: %s != %s", k0, k2)
	}
}

func TestRangeDetectionFailsClosedWhenBlockCannotBeRead(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "unavailable", http.StatusBadGateway)
	}))
	defer srv.Close()
	p := &Parser{Client: srv.Client(), UA: "test", Timeout: 5 * time.Second}
	tpl := AdTemplate{ID: "tpl", Version: 1, Width: templateThumbW, Height: templateThumbH,
		FrameCount: 5, FPS: 25, Duration: 0.2,
		Samples: []TemplateSample{{Time: 0, Thumb: make([]byte, templateThumbW*templateThumbH)}}}
	site := &Site{ID: "x", AdTemplates: []AdTemplate{tpl}}
	segs := []Segment{{Idx: 1, Dur: 10, Disc: true, Name: "/a.ts"}, {Idx: 2, Dur: 5, Name: "/b.ts"}}
	rr := p.detectRangeAds(segs, site, srv.URL+"/")
	if rr == nil || len(rr.FallbackDrops) != 2 || rr.FallbackDrops[0] != 1 || rr.FallbackDrops[1] != 2 {
		t.Fatalf("抓取失败应保守整块丢弃: %+v", rr)
	}
	if len(rr.Trims) != 0 || len(rr.Drops) != 0 {
		t.Fatalf("不可验证时不应尝试精确裁剪: %+v", rr)
	}
}

func TestRenderCleanM3URank(t *testing.T) {
	lines := []string{
		"#EXTM3U", "#EXT-X-VERSION:3", "#EXT-X-TARGETDURATION:18", "#EXT-X-MEDIA-SEQUENCE:0",
		"#EXTINF:4.0,", "a.ts",
		"#EXT-X-DISCONTINUITY", "#EXTINF:13.0,", "b.ts",
		"#EXTINF:17.0,", "c.ts",
		"#EXT-X-DISCONTINUITY", "#EXTINF:4.0,", "d.ts",
		"#EXT-X-ENDLIST",
	}
	segs := []Segment{
		{Idx: 1, Dur: 4, Name: "a.ts"}, {Idx: 2, Dur: 13, Disc: true, Name: "b.ts"},
		{Idx: 3, Dur: 17, Name: "c.ts"}, {Idx: 4, Dur: 4, Disc: true, Name: "d.ts"},
	}
	trims := map[int]SegmentTrim{
		2: {Index: 2, SourceURL: "http://x/b.ts", StartFrame: 0, EndFrame: 100, TotalFrame: 325, FPS: 25, Duration: 4.023},
		3: {Index: 3, SourceURL: "http://x/c.ts", StartFrame: 250, EndFrame: 350, TotalFrame: 425, FPS: 25, Duration: 4.023},
	}
	out, removed := RenderCleanM3U8(lines, segs, nil, trims, "http://x/hls/", "http://local/ts?i=")
	if removed != 0 {
		t.Fatalf("removed=%d want 0", removed)
	}
	if got := countLine(out, "http://local/ts?i=2"); got != 1 {
		t.Fatalf("trim segment 2 URI 未改写: %s", out)
	}
	if got := countLine(out, "http://local/ts?i=3"); got != 1 {
		t.Fatalf("trim segment 3 URI 未改写: %s", out)
	}
	if got := countLine(out, "#EXTINF:4.023000,"); got != 2 {
		t.Fatalf("裁剪段 EXTINF 应各有一行, got %d\n%s", got, out)
	}
	if got := countLine(out, "#EXT-X-DISCONTINUITY"); got < 3 {
		t.Fatalf("裁剪段后缺少补齐的 DISCONTINUITY, got %d\n%s", got, out)
	}
}

func countLine(s, want string) int {
	n := 0
	for _, l := range splitLines(s) {
		if l == want {
			n++
		}
	}
	return n
}

func splitLines(s string) []string {
	var out []string
	cur := ""
	for _, r := range s {
		if r == '\n' {
			out = append(out, cur)
			cur = ""
		} else if r != '\r' {
			cur += string(r)
		}
	}
	out = append(out, cur)
	return out
}

// 真实样本测试默认跳过；设置 QCB_SAMPLE_DIR（或把样本放到 %TEMP%\qcb-samples）后运行。
func realSampleDir(t *testing.T) string {
	dir := os.Getenv("QCB_SAMPLE_DIR")
	if dir == "" {
		dir = filepath.Join(os.TempDir(), "qcb-samples")
	}
	for _, n := range []string{"seg-150.ts", "seg-151.ts", "seg-450.ts", "seg-451.ts"} {
		if _, err := os.Stat(filepath.Join(dir, n)); err != nil {
			t.Skipf("真实样本不存在，跳过: %v", err)
		}
	}
	return dir
}

func TestRealTemplateTrainOnBlockAHoldoutBlockB(t *testing.T) {
	dir := realSampleDir(t)
	srv := httptest.NewServer(http.FileServer(http.Dir(dir)))
	defer srv.Close()
	// 仅用 150/151 的段内区间训练；450/451 完全不参与学习与阈值调整。
	train := []LearnRange{
		{Index: 150, Dur: 13.103, Start: 3.92, End: 13.08, URL: srv.URL + "/seg-150.ts", Kind: MarkAd},
		{Index: 151, Dur: 17.02, Start: 0, End: 10.68, URL: srv.URL + "/seg-151.ts", Kind: MarkAd},
	}
	tpls, failures := BuildTemplatesFromRanges(srv.Client(), "test", train, 30*time.Second)
	if len(failures) != 0 || len(tpls) != 1 {
		t.Fatalf("templates=%d failures=%v", len(tpls), failures)
	}
	tpl := tpls[0]
	if tpl.FrameCount != 496 || math.Abs(tpl.Duration-19.84) > 0.001 || len(tpl.Samples) != 100 {
		t.Fatalf("模板尺寸异常: frames=%d duration=%.4f samples=%d", tpl.FrameCount, tpl.Duration, len(tpl.Samples))
	}
	p := &Parser{
		Client: srv.Client(), UA: "test", Timeout: 30 * time.Second,
		Sites: []Site{{ID: "xgplay17", CacheSubdir: "xgplay17", AdTemplates: tpls}},
		Cache: &Cache{Dir: t.TempDir(), TTL: time.Hour},
	}
	segs := []Segment{
		{Idx: 450, Dur: 14.063, Disc: true, Name: "/seg-450.ts"},
		{Idx: 451, Dur: 13.909, Name: "/seg-451.ts"},
	}
	rr := p.detectRangeAds(segs, &p.Sites[0], srv.URL+"/")
	if rr == nil || len(rr.Errors) != 0 {
		t.Fatalf("detectRangeAds = %+v", rr)
	}
	tr450, ok450 := rr.Trims[450]
	tr451, ok451 := rr.Trims[451]
	if !ok450 || !ok451 || len(rr.Drops) != 0 {
		t.Fatalf("期望 450 保留前缀、451 保留后缀，实际 trims=%+v drops=%v ranges=%+v", rr.Trims, rr.Drops, rr.RangeHits)
	}
	if tr450.StartFrame != 0 || tr450.EndFrame != 100 || tr450.TotalFrame != 351 {
		t.Fatalf("450 trim = %+v", tr450)
	}
	if tr451.StartFrame != 245 || tr451.EndFrame != 345 || tr451.TotalFrame != 345 {
		t.Fatalf("451 trim = %+v", tr451)
	}
	if math.Abs(tr450.Duration-4.02322) > 0.001 || math.Abs(tr451.Duration-4.02322) > 0.001 {
		t.Fatalf("裁剪 EXTINF 估计异常: 450=%f 451=%f", tr450.Duration, tr451.Duration)
	}
	// 真实重编码只保留正片 100 帧/段，验证缓存复用。
	for _, trim := range []SegmentTrim{tr450, tr451} {
		path, err := p.MaterializeSegmentTrim(trim, "xgplay17")
		if err != nil {
			t.Fatalf("MaterializeSegmentTrim(%d): %v", trim.Index, err)
		}
		n, err := probeFrameCount(path)
		if err != nil || n != 100 {
			t.Fatalf("裁剪 %d 帧数=%d err=%v，期望 100", trim.Index, n, err)
		}
		path2, err := p.MaterializeSegmentTrim(trim, "xgplay17")
		if err != nil || path2 != path {
			t.Fatalf("缓存复用失败: %q %q %v", path, path2, err)
		}
	}
	// Range 输出应被记录为可读计划（sidecar 是公开媒体端点的唯一入口）。
	key := CacheKeyForSite("http://example/play.m3u8", &p.Sites[0])
	plan := &CleanPlan{Version: RangeCleanVersion, CacheSubdir: "xgplay17", Trims: rr.Trims}
	if err := p.Cache.WriteCleanPlan("xgplay17", key, plan); err != nil {
		t.Fatal(err)
	}
	got := ReadCleanPlan(p.Cache.Dir, "xgplay17", key)
	if got == nil || len(got.Trims) != 2 {
		b, _ := json.Marshal(got)
		t.Fatalf("plan sidecar 读取失败: %s", b)
	}
}

package core

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// prefilterFixture 构造一个「每个 ~20s 一块、广告块在片中出现两次」的播放列表，
// 每条 TS 用 ETag 标记内容：相同内容的段共享 ETag，用于验证重复内容预筛。
func prefilterFixture(t *testing.T, blocks int, dupeAt [2]int, adBlocks [2]int) (*httptest.Server, []Segment, *Parser) {
	t.Helper()
	var lines []string
	lines = append(lines, "#EXTM3U", "#EXT-X-VERSION:3", "#EXT-X-TARGETDURATION:8", "#EXT-X-MEDIA-SEQUENCE:0")
	etags := map[string]string{}
	for b := 0; b < blocks; b++ {
		lines = append(lines, "#EXT-X-DISCONTINUITY")
		for k := 0; k < 5; k++ {
			lines = append(lines, "#EXTINF:4.000,", fmt.Sprintf("b%03d-s%d.ts", b, k))
			if b == adBlocks[0] || b == adBlocks[1] || b == dupeAt[0] || b == dupeAt[1] {
				// 广告/重复块的 ETag 只由「块内位置」决定 → 不同块同内容。
				etags[fmt.Sprintf("/b%03d-s%d.ts", b, k)] = fmt.Sprintf("\"ad-%d\"", k)
			} else {
				etags[fmt.Sprintf("/b%03d-s%d.ts", b, k)] = fmt.Sprintf("\"body-%d-%d\"", b, k)
			}
		}
	}
	lines = append(lines, "#EXT-X-ENDLIST")
	pl := strings.Join(lines, "\n") + "\n"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/index.m3u8" {
			_, _ = w.Write([]byte(pl))
			return
		}
		if r.Method == http.MethodHead {
			if et, ok := etags[r.URL.Path]; ok {
				w.Header().Set("ETag", et)
				w.Header().Set("Content-Length", "1024")
				w.WriteHeader(http.StatusOK)
				return
			}
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	segs, _ := ParseSegments(pl)
	p := &Parser{Client: srv.Client(), UA: "prefilter-test", Timeout: 5 * time.Second,
		Cache: &Cache{Dir: t.TempDir(), TTL: time.Hour}}
	t.Cleanup(srv.Close)
	return srv, segs, p
}

// TestRangePrefilterFindsDuplicateBlocks 验证：只靠 HEAD 内容签名就能把
// 「同内容、不同段号」的块挑出来，并且候选块号正确。
func TestRangePrefilterFindsDuplicateBlocks(t *testing.T) {
	srv, segs, p := prefilterFixture(t, 20, [2]int{3, 17}, [2]int{3, 17})
	blocks := shortDiscBlocks(segs, rangeMaxBlockSec)
	if len(blocks) != 20 {
		t.Fatalf("blocks=%d want 20", len(blocks))
	}
	plan, ok := p.planRangePrefilter(segs, blocks, srv.URL+"/", &Site{AdTemplates: []AdTemplate{{FrameCount: 100, FPS: 25, Duration: 4}}})
	if !ok || plan == nil {
		t.Fatalf("预筛应发现重复块: ok=%v plan=%+v", ok, plan)
	}
	got := map[int]bool{}
	for _, b := range plan.candidates {
		got[b.Start] = true
	}
	if !got[blocks[3].Start] || !got[blocks[17].Start] {
		t.Fatalf("候选块应包含第 3、17 块，实际 %+v（全部 blocks=%+v）", plan.candidates, blocks)
	}
	if plan.info.Mode != "duplicate-head" || plan.info.DuplicateGroups < 1 {
		t.Fatalf("预筛审计字段不对: %+v", plan.info)
	}
	if plan.info.SampledSegments == 0 {
		t.Fatalf("应记录采样段数: %+v", plan.info)
	}
}

// TestRangePrefilterUnavailableFallsBack 验证：源站连段请求都拒绝（403，HEAD 与 Range GET 都失败）时
// 不启用预筛，调用方必须退回全量扫描——「拿不到签名」绝不能当成「没有重复」。
func TestRangePrefilterUnavailableFallsBack(t *testing.T) {
	var lines []string
	lines = append(lines, "#EXTM3U", "#EXT-X-VERSION:3")
	for b := 0; b < 20; b++ {
		lines = append(lines, "#EXT-X-DISCONTINUITY")
		for k := 0; k < 5; k++ {
			lines = append(lines, "#EXTINF:4.000,", fmt.Sprintf("b%03d-s%d.ts", b, k))
		}
	}
	lines = append(lines, "#EXT-X-ENDLIST")
	pl := strings.Join(lines, "\n") + "\n"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/index.m3u8" {
			_, _ = w.Write([]byte(pl))
			return
		}
		// 段请求一律 403：既拿不到校验头，也拿不到 Range 内容。
		http.Error(w, "forbidden", http.StatusForbidden)
	}))
	defer srv.Close()
	segs, _ := ParseSegments(pl)
	p := &Parser{Client: srv.Client(), UA: "t", Timeout: 5 * time.Second, Cache: &Cache{Dir: t.TempDir(), TTL: time.Hour}}
	blocks := shortDiscBlocks(segs, rangeMaxBlockSec)
	if plan, ok := p.planRangePrefilter(segs, blocks, srv.URL+"/", &Site{AdTemplates: []AdTemplate{{ID: "x"}}}); ok {
		t.Fatalf("没有内容签名时不应启用预筛，实际 plan=%+v", plan)
	}
}

// TestRangePrefilterRangeSignatureFallback 验证：源站完全不给 ETag/Last-Modified（只支持 GET），
// 预筛仍能用「Range 取前 64KB 的哈希」找出重复块，而不是退回全量扫描。
func TestRangePrefilterRangeSignatureFallback(t *testing.T) {
	var lines []string
	lines = append(lines, "#EXTM3U", "#EXT-X-VERSION:3")
	for b := 0; b < 20; b++ {
		lines = append(lines, "#EXT-X-DISCONTINUITY")
		for k := 0; k < 5; k++ {
			lines = append(lines, "#EXTINF:4.000,", fmt.Sprintf("b%03d-s%d.ts", b, k))
		}
	}
	lines = append(lines, "#EXT-X-ENDLIST")
	pl := strings.Join(lines, "\n") + "\n"
	// 第 3 与第 17 块内容完全相同（前 64KB 相同），其余块各不相同。
	body := func(b, k int) []byte {
		if b == 17 {
			b = 3
		}
		out := make([]byte, 8192)
		for i := range out {
			out[i] = byte((b*31 + k*7 + i) % 251)
		}
		return out
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/index.m3u8" {
			_, _ = w.Write([]byte(pl))
			return
		}
		var b, k int
		if _, err := fmt.Sscanf(r.URL.Path, "/b%03d-s%d.ts", &b, &k); err != nil {
			http.NotFound(w, r)
			return
		}
		switch r.Method {
		case http.MethodHead:
			w.Header().Set("Content-Length", "8192") // 故意不给 ETag/Last-Modified
			w.WriteHeader(http.StatusOK)
		case http.MethodGet:
			data := body(b, k)
			if rg := r.Header.Get("Range"); strings.HasPrefix(rg, "bytes=0-") {
				w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(data)-1, len(data)))
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write(data)
				return
			}
			_, _ = w.Write(data)
		}
	}))
	defer srv.Close()
	segs, _ := ParseSegments(pl)
	p := &Parser{Client: srv.Client(), UA: "t", Timeout: 5 * time.Second, Cache: &Cache{Dir: t.TempDir(), TTL: time.Hour}}
	blocks := shortDiscBlocks(segs, rangeMaxBlockSec)
	plan, ok := p.planRangePrefilter(segs, blocks, srv.URL+"/", &Site{AdTemplates: []AdTemplate{{ID: "x"}}})
	if !ok || plan == nil {
		t.Fatalf("Range 签名兜底应能发现重复块: ok=%v", ok)
	}
	got := map[int]bool{}
	for _, c := range plan.candidates {
		got[c.Start] = true
	}
	if !got[blocks[3].Start] || !got[blocks[17].Start] {
		t.Fatalf("候选应含第 3、17 块，实际 %+v", plan.candidates)
	}
}

// TestRangeDurationPrefilterMatchesAdLength 验证时长预筛：
// 单块时长≈广告时长、以及「相邻两块之和≈广告时长」（跨块广告）都能被选中。
func TestRangeDurationPrefilterMatchesAdLength(t *testing.T) {
	// 块结构：正片块都是 8s（离 19.76s 足够远，不进候选）；
	// 第 2 块 19.76s（广告在单块内），第 4、5 块 13.08+6.68=19.76s（广告跨两块）。
	var segs []Segment
	durs := [][]float64{
		{4, 4},                   // 块0 8s
		{4, 4},                   // 块1 8s
		{4, 4, 4, 3.88, 3.88},    // 块2 19.76s ← 候选
		{4, 4},                   // 块3 8s
		{3.27, 3.27, 3.27, 3.27}, // 块4 13.08s ┐
		{3.34, 3.34},             // 块5 6.68s  ┘ 合计 19.76s ← 候选
		{4, 4},                   // 块6 8s
	}
	idx := 0
	for _, bd := range durs {
		for k, d := range bd {
			idx++
			segs = append(segs, Segment{Idx: idx, Dur: d, Name: fmt.Sprintf("s%d.ts", idx), Disc: k == 0})
		}
	}
	blocks := shortDiscBlocks(segs, rangeMaxBlockSec)
	site := &Site{AdTemplates: []AdTemplate{{ID: "tpl", FrameCount: 494, FPS: 25, Duration: 19.76}}}
	plan, ok := planRangeDurationPrefilter(segs, blocks, site)
	if !ok || plan == nil {
		t.Fatalf("时长预筛应命中 19.76s 的块: ok=%v", ok)
	}
	if len(plan.candidates) != 3 {
		t.Fatalf("候选应含单块第 2 块与跨块第 4、5 块，实际 %+v", plan.candidates)
	}
	want := map[int]bool{blocks[2].Start: true, blocks[4].Start: true, blocks[5].Start: true}
	for _, c := range plan.candidates {
		if !want[c.Start] {
			t.Fatalf("候选块有多余项: %+v（全部 %+v）", c, plan.candidates)
		}
	}
	if plan.info.Mode != "duration" {
		t.Fatalf("mode=%q", plan.info.Mode)
	}

	// 候选过多时不启用（避免为了几十个候选把整片再解一遍）。
	var manySegs []Segment
	for b := 0; b < 20; b++ {
		for k := 0; k < 2; k++ {
			idx := b*2 + k + 1
			manySegs = append(manySegs, Segment{Idx: idx, Dur: 4, Name: fmt.Sprintf("m%d.ts", idx), Disc: k == 0})
		}
	}
	manyBlocks := shortDiscBlocks(manySegs, rangeMaxBlockSec)
	manySite := &Site{AdTemplates: []AdTemplate{{ID: "tpl", FrameCount: 200, FPS: 25, Duration: 8}}}
	if plan, ok := planRangeDurationPrefilter(manySegs, manyBlocks, manySite); ok {
		t.Fatalf("候选超上限时不应启用时长预筛，实际 %d 个候选: %+v", len(plan.candidates), plan.info)
	}
}

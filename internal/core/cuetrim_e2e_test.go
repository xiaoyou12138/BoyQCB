package core

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 端到端：播放列表（长片，两个插播位）→ Clean → 净化 m3u8 + plan.json → 裁剪段可产出。
// 用本地真实固件（benchdata/cuetrim/a1 = 52233 的两个插播位）当源站，不依赖外网。
func TestCueCleanEndToEnd(t *testing.T) {
	dir := cueFixtureDir(t, "a1")
	srv, _ := cueFixtureServer(t, dir)

	var b strings.Builder
	b.WriteString("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:18\n#EXT-X-MEDIA-SEQUENCE:0\n")
	// 1..149：4s 一段（共 596s），149 之后进入插播位块
	for i := 1; i <= 149; i++ {
		b.WriteString("#EXTINF:4.000,\nmissing.ts\n")
	}
	b.WriteString("#EXT-X-DISCONTINUITY\n#EXTINF:9.983,\n0150.ts\n")
	b.WriteString("#EXTINF:17.740,\n0151.ts\n")
	b.WriteString("#EXT-X-DISCONTINUITY\n")
	// 152..449：4s 一段（共 1192s，累计 1815.7s）
	for i := 152; i <= 449; i++ {
		b.WriteString("#EXTINF:4.000,\nmissing.ts\n")
	}
	b.WriteString("#EXT-X-DISCONTINUITY\n#EXTINF:12.223,\n0450.ts\n")
	b.WriteString("#EXTINF:4.799,\n0451.ts\n")
	b.WriteString("#EXTINF:10.495,\n0452.ts\n")
	b.WriteString("#EXT-X-DISCONTINUITY\n#EXTINF:4.000,\nmissing.ts\n")
	b.WriteString("#EXT-X-ENDLIST\n")
	plPath := filepath.Join(dir, "index.m3u8")
	if err := os.WriteFile(plPath, []byte(b.String()), 0o644); err != nil {
		t.Fatalf("写 playlist: %v", err)
	}
	t.Cleanup(func() { os.Remove(plPath) })

	cacheDir := t.TempDir()
	site := Site{
		ID: "xg", Name: "西瓜", ParseType: "duration", CacheSubdir: "XG",
		URLPrefixes: []string{"127.0.0.1"}, DetectMode: "cueblock",
		CueSeconds: []float64{600, 1820}, CueWindow: 8, CueMaxBlockSec: 35, CueMaxBlockSegs: 5,
		Enabled: true,
	}
	settings := &Settings{FetchTimeout: 60, MatchTolerance: 0.05, UseHashCheck: false, CacheTTL: 3600}
	p := NewParser(settings, []Site{site}, nil, cacheDir)
	p.UA = "Mozilla/5.0 (test)"
	if _, err := mediaCommand(t.Context(), "ffmpeg", "-hide_banner", "-version"); err != nil {
		t.Skip("ffmpeg 不可用")
	}

	link := srv.URL + "/index.m3u8"
	res, detail := p.Clean(link, "http://127.0.0.1:8091")
	if res == nil || res.Code != 200 {
		t.Fatalf("Clean 失败: %+v", res)
	}
	t.Logf("Clean: msg=%q hits=%v total=%d kept=%d", res.Msg, detail.Hits, detail.TotalSegs, detail.KeptSegs)

	cleanText := detail.CleanText
	if !strings.Contains(cleanText, "/api/clean/ts?") {
		t.Fatalf("净化列表里没有段内裁剪端点:\n%s", headLines(cleanText, 20))
	}

	key := CacheKeyForSite(link, &site)
	planPath := filepath.Join(cacheDir, "XG", strings.TrimSuffix(key, ".m3u8")+".plan.json")
	raw, err := os.ReadFile(planPath)
	if err != nil {
		t.Fatalf("读 plan: %v", err)
	}
	var plan CleanPlan
	if err := json.Unmarshal(raw, &plan); err != nil {
		t.Fatalf("解析 plan: %v", err)
	}
	for _, idx := range []int{150, 151, 450, 452} {
		if _, ok := plan.Trims[idx]; !ok {
			t.Fatalf("缺少第 %d 段裁剪（该段含广告但不应整段删除）: %+v", idx, plan.Trims)
		}
	}
	// 451 整段广告：整段删除走的是「整段命中」，落在 CleanText 的命中区间里
	if len(detail.Hits) != 1 || detail.Hits[0][0] != 451 || detail.Hits[0][1] != 451 {
		t.Fatalf("451 段整段是广告，应被整段剔除；hits=%v", detail.Hits)
	}
	if strings.Contains(cleanText, "missing.ts\n#EXTINF:4.799") {
		t.Fatalf("451 段（广告）仍留在净化列表里")
	}
	// 正片段（149 / 152 / 453）不得出现在裁剪或删除里
	for _, idx := range []int{149, 152, 453, 454} {
		if _, ok := plan.Trims[idx]; ok {
			t.Fatalf("第 %d 段是正片，被误裁", idx)
		}
		if containsInt(plan.Drops, idx) {
			t.Fatalf("第 %d 段是正片，被误删", idx)
		}
	}

	// 实际产出一个裁剪段，校验可解码且帧数一致
	tr := plan.Trims[150]
	outPath, err := p.MaterializeSegmentTrim(tr, "XG")
	if err != nil {
		t.Fatalf("裁剪段产出失败: %v", err)
	}
	st, err := os.Stat(outPath)
	if err != nil || st.Size() == 0 {
		t.Fatalf("裁剪产物为空: %v", err)
	}
	frames, err := p.decodeGray(t.Context(), outPath, 0, 0)
	if err != nil {
		t.Fatalf("裁剪产物解码失败: %v", err)
	}
	want := tr.EndFrame - tr.StartFrame
	if absInt(len(frames)-want) > 1 {
		t.Fatalf("裁剪产物帧数 %d，期望 %d", len(frames), want)
	}
	t.Logf("裁剪段 150 产出 %s bytes=%d frames=%d（期望 %d）",
		filepath.Base(outPath), st.Size(), len(frames), want)
}

func headLines(s string, n int) string {
	lines := strings.Split(s, "\n")
	if len(lines) > n {
		lines = lines[:n]
	}
	return strings.Join(lines, "\n")
}

var _ = fmt.Sprint

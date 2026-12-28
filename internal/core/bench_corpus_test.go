package core

// 语料构建：把真实片源的候选块/边界段/正片样本落到本地，形成后续所有实验共用的只读语料。
//
// 只跑一次（真实网络）：go test ./internal/core -run TestBenchCorpus -v
// 之后的实验全部读本地副本，通过本地重放服务度量，避免把网络抖动写进 CPU 结论。

import (
	"encoding/json"
	"fmt"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"testing"
	"time"
)

const (
	bxFilmA = "https://svip.xgplay17.com/2026-12-21/52648_zpItKxzyRmYqNGjOH8/index.m3u8"
	bxFilmB = "https://v15.wsyzym3u8.com/202609/23/0gW1tZLA9S27/video/index.m3u8"
)

// bxFilmCorpus 是一部片的落盘语料。
type bxFilmCorpus struct {
	Name       string  `json:"name"`
	SiteID     string  `json:"site_id"`
	Entry      string  `json:"entry"`
	SubURL     string  `json:"sub_url"`
	Base       string  `json:"base"`
	TotalSegs  int     `json:"total_segs"`
	TotalDur   float64 `json:"total_dur"`
	DiscCount  int     `json:"disc_count"`
	Blocks     [][2]int `json:"blocks"`
	Segs       []bxSeg `json:"segs"`       // 全量片段的元信息（未下载的 Bytes=0）
	Downloaded []int   `json:"downloaded"` // 已落盘的片段号
	FetchedAt  string  `json:"fetched_at"`
}

func bxSiteFor(t *testing.T, p *Parser, link string) *Site {
	t.Helper()
	s := p.FindSite(link)
	if s == nil {
		t.Fatalf("规则库里没有匹配 %s 的站点", link)
	}
	return s
}

// bxSegsFromPlaylist 把线上解析结果转成语料结构的片段元信息。
func bxSegsFromPlaylist(pl *Playlist) []bxSeg {
	raw, _ := ParseSegments(pl.Content)
	segs := make([]bxSeg, len(raw))
	for i, s := range raw {
		segs[i] = bxSeg{Idx: s.Idx, Dur: s.Dur, URL: segmentURL(pl.Base, s.Name),
			Disc: s.Disc, DiscPair: s.DiscPair, Block: -1, AdLabel: "unknown"}
	}
	// 标块号
	b := 0
	for i := range segs {
		if i > 0 && segs[i].Disc {
			b++
		}
		segs[i].Block = b
	}
	return segs
}

// bxBlockList 返回块边界（0-based 闭区间）。
func bxBlockList(segs []bxSeg) [][2]int { return bxBlocks(segs) }

// bxBuildCorpus 解析一部片并挑出需要下载的片段：候选短块 + 边界邻居 + 正片样本。
func bxBuildCorpus(t *testing.T, p *Parser, name, entry string, bodySamples int) *bxFilmCorpus {
	t.Helper()
	site := bxSiteFor(t, p, entry)
	pl, err := ResolvePlaylistOpt(p.Client, entry, p.UA, p.Timeout, site.EffIndexMode(), site.StreamPick, site.FixedSub)
	if err != nil {
		t.Fatalf("[%s] ResolvePlaylist: %v", name, err)
	}
	segs := bxSegsFromPlaylist(pl)
	if len(segs) == 0 {
		t.Fatalf("[%s] 没有片段", name)
	}
	// 原始解析结果（core.Segment）用于跑线上检测逻辑
	rawSegs, _ := ParseSegments(pl.Content)

	c := &bxFilmCorpus{
		Name: name, SiteID: site.ID, Entry: entry, SubURL: pl.URL, Base: pl.Base,
		TotalSegs: len(segs), Blocks: bxBlockList(segs),
		Segs: segs,
	}
	for _, s := range segs {
		c.TotalDur += s.Dur
		if s.Disc {
			c.DiscCount++
		}
	}

	// 候选短块（线上 range-clean 只扫这些）
	cands := shortDiscBlocks(rawSegs, rangeMaxBlockSec)
	pick := map[int]bool{}
	blockInfo := make([]string, 0, len(cands))
	for _, blk := range cands {
		d := 0.0
		for i := blk.Start; i <= blk.End; i++ {
			d += rawSegs[i].Dur
			pick[i] = true
		}
		blockInfo = append(blockInfo, fmt.Sprintf("%d-%d(%.1fs)", rawSegs[blk.Start].Idx, rawSegs[blk.End].Idx, d))
		// 边界邻居：块前一后各 1 段，用于验证边界处理
		if blk.Start-1 >= 0 {
			pick[blk.Start-1] = true
		}
		if blk.End+1 < len(rawSegs) {
			pick[blk.End+1] = true
		}
	}
	t.Logf("[%s] 片段 %d，总时长 %.1fs，DISC %d，候选短块 %v", name, c.TotalSegs, c.TotalDur, c.DiscCount, blockInfo)

	// 正片样本：从最长的块里均匀抽 bodySamples 段（用于 exp3/exp4 的负样本与帧比对）
	longest := -1
	longestN := 0
	for bi, b := range c.Blocks {
		n := b[1] - b[0] + 1
		if n > longestN {
			longest, longestN = bi, n
		}
	}
	if longest >= 0 && bodySamples > 0 {
		b := c.Blocks[longest]
		for k := 0; k < bodySamples; k++ {
			i := b[0] + (b[1]-b[0])*k/maxInt(bodySamples-1, 1)
			if i >= 0 && i < len(segs) {
				pick[i] = true
			}
		}
	}

	idx := make([]int, 0, len(pick))
	for i := range pick {
		idx = append(idx, i)
	}
	sort.Ints(idx)
	toDL := make([]bxSeg, 0, len(idx))
	for _, i := range idx {
		toDL = append(toDL, segs[i])
	}

	dir := bxDir(t, "src"+name)
	got := bxDownload(t, dir, toDL, 6)
	byIdx := map[int]bxSeg{}
	failures := 0
	for _, s := range got {
		if s.Bytes == 0 {
			failures++
			t.Logf("[%s] 段 %d 抓取失败: %s", name, s.Idx, s.Note)
			continue
		}
		byIdx[s.Idx] = s
	}
	for i := range c.Segs {
		if s, ok := byIdx[c.Segs[i].Idx]; ok {
			c.Segs[i].Bytes = s.Bytes
			c.Segs[i].File = s.File
			c.Segs[i].FetchMs = s.FetchMs
			c.Segs[i].Hops = s.Hops
			c.Downloaded = append(c.Downloaded, c.Segs[i].Idx)
		}
	}
	c.FetchedAt = nowStamp()
	if len(c.Downloaded) == 0 {
		t.Fatalf("[%s] 所有片段都抓取失败", name)
	}
	t.Logf("[%s] 已落盘 %d 段（失败 %d）", name, len(c.Downloaded), failures)
	bxWriteJSON(t, filepath.Join(dir, "corpus.json"), c)
	return c
}

func nowStamp() string {
	return time.Now().Format("2006-01-02 15:04:05")
}

func TestBenchCorpus(t *testing.T) {
	if os.Getenv("QCB_BENCH_SKIP_NET") != "" {
		t.Skip("QCB_BENCH_SKIP_NET 已设置")
	}
	cacheDir := bxDir(t, "cache")
	p := bxParser(t, cacheDir, nil)

	corpusA := bxBuildCorpus(t, p, "A", bxFilmA, 10)
	// 片源 B 用真实规则里的另一部片（同族站点，但检测模式与分片形态不同）
	if os.Getenv("QCB_BENCH_ONLY_A") == "" {
		_ = bxBuildCorpus(t, p, "B", bxFilmB, 10)
	}

	// 线上结构检测（不含模板）对片源 A 的判定，写进报告作为「当前基线」
	site := bxSiteFor(t, p, bxFilmA)
	rawSegs, _ := ParseSegments(string(mustRead(t, filepath.Join(bxRoot(t), "benchdata", "index.m3u8"))))
	if len(rawSegs) == 0 {
		pl, err := ResolvePlaylistOpt(p.Client, bxFilmA, p.UA, p.Timeout, site.EffIndexMode(), site.StreamPick, site.FixedSub)
		if err != nil {
			t.Fatalf("resolve: %v", err)
		}
		rawSegs, _ = ParseSegments(pl.Content)
	}
	hits := p.detectAds(rawSegs, site, corpusA.Base)
	t.Logf("片源 A 结构检测命中: %v（mode=%s）", hits, site.EffDetectMode())
	bxWriteJSON(t, filepath.Join(bxOut(t, "raw"), "filmA_structural_hits.json"),
		map[string]any{"hits": hits, "mode": site.EffDetectMode(), "fingerprints": site.AdsFPList()})
}

func mustRead(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return b
}

// ---------------------------------------------------------------- 人工标签

// bxMarksRanges 从 data/marks.json 读某部片的人工段内标记（真实业务里的人工结论）。
type bxMarkRec struct {
	URL      string  `json:"url"`
	SubURL   string  `json:"sub_url"`
	TotalSeg int     `json:"total_segs"`
	Segs     []struct {
		Index int     `json:"index"`
		Dur   float64 `json:"dur"`
		Kind  string  `json:"kind"`
	} `json:"segs"`
	Ranges []struct {
		Index int     `json:"index"`
		Start float64 `json:"start"`
		End   float64 `json:"end"`
		Kind  string  `json:"kind"`
	} `json:"ranges"`
}

func bxLoadMarks(t *testing.T, wantHost string) []bxMarkRec {
	t.Helper()
	var f struct {
		Records map[string]bxMarkRec `json:"records"`
	}
	b := mustRead(t, filepath.Join(bxRoot(t), "data", "marks.json"))
	if err := json.Unmarshal(b, &f); err != nil {
		t.Fatalf("marks.json: %v", err)
	}
	out := []bxMarkRec{}
	for _, r := range f.Records {
		u, err := url.Parse(r.URL)
		if err != nil || u.Host == "" {
			continue
		}
		if wantHost != "" && u.Host != wantHost {
			continue
		}
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return len(out[i].Segs) > len(out[j].Segs) })
	return out
}

// ---------------------------------------------------------------- 帧级真值

// bxDumpBlockFrames 把某块各段的 32x18 灰度帧缓存到磁盘，供所有实验复用。
func bxDumpBlockFrames(t *testing.T, srcDir string, segs []bxSeg) map[int][]byte {
	t.Helper()
	out := map[int][]byte{}
	for _, s := range segs {
		if s.File == "" {
			continue
		}
		path := filepath.Join(srcDir, s.File)
		frames, n, _, _ := bxFramesRaw(t, path)
		out[s.Idx] = frames
		t.Logf("段 %d: %d 帧（%.3fs）", s.Idx, n, s.Dur)
	}
	return out
}

// bxMeanAbsEnergy 灰度帧的平均亮度，用于粗判黑屏/场景切换。
func bxMeanAbsEnergy(frames []byte, n int) []float64 {
	const npx = 32 * 18
	out := make([]float64, n)
	for i := 0; i < n; i++ {
		s := 0
		for j := 0; j < npx; j++ {
			s += int(frames[i*npx+j])
		}
		out[i] = float64(s) / npx
	}
	return out
}

// bxFrameDeltas 相邻帧平均绝对差（场景切换检测）。
func bxFrameDeltas(frames []byte, n int) []float64 {
	const npx = 32 * 18
	out := make([]float64, 0, n-1)
	for i := 1; i < n; i++ {
		s := 0
		a := frames[(i-1)*npx : i*npx]
		b := frames[i*npx : (i+1)*npx]
		for j := 0; j < npx; j++ {
			d := int(b[j]) - int(a[j])
			if d < 0 {
				d = -d
			}
			s += d
		}
		out = append(out, float64(s)/npx)
	}
	return out
}

var _ = math.Abs

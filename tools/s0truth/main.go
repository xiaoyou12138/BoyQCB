// s0truth 生成 S0 留出块的帧级真值（独立于 internal/core 的检测代码）。
//
// 约束（来自 captain 的 t4 更正）：
//   - 解码一律用第三方 ffmpeg（F:\tools\ffmpeg\bin），解码口径固定为
//     setsar=1,scale=32:18:force_original_aspect_ratio=decrease,pad,format=gray —— 即 S2 加 setsar=1 之后的口径。
//   - 真值推导只用「像素对角矩阵 + 块内帧间差切点」，不 import dytt_parser_go/internal/core，
//     避免用被测代码自报的数字当真值。
//
// 用法：
//
//	go run ./tools/s0truth            # 生成 benchdata/s0/blocks/*.raw + docs/range-clean/verify/s0/data/truth.json
//	go run ./tools/s0truth -only A1   # 只重算某块
package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
)

const (
	thumbW = 32
	thumbH = 18
	npx    = thumbW * thumbH
)

var (
	ffmpegPath  = `F:\tools\ffmpeg\bin\ffmpeg.exe`
	ffprobePath = `F:\tools\ffmpeg\bin\ffprobe.exe`
)

// ---------------------------------------------------------------- 块矩阵定义

type blockSpec struct {
	ID         string   // 块 ID（报告里用）
	Source     string   // A / B / F
	Label      string   // ad / body
	TS         string   // 输入 TS（相对仓库根）
	Parts      []string // 若非空，先把这些 TS 顺序拼接到 .s0ts/B_id.ts 再解码
	TplID      string   // 用于对齐的模板 ID（空 = 不做对齐，真值按人工标注给出）
	TplFrom    string   // 模板来源块 ID + 帧区间 "A0:144-640"
	Truth      [][2]int // 人工标注真值（帧级，[start,end)）；nil 表示由对齐推导
	TruthAll   bool     // 真值 = 整块都是广告（End 取解码帧数）
	Provenance string
}

// 模板：从某个块的帧区间取密帧，再按 step 采样成 AdTemplate 兼容 JSON。
type tplSpec struct {
	ID        string
	BlockFrom string   // 源块 ID
	Parts     []string // 若非空：单独拼接并解码这些段作为模板源（不依赖块解码结果）
	Lo, Hi    int      // 帧区间 [Lo,Hi)
	FPS       float64
	Note      string
}

func root() string {
	dir, _ := os.Getwd()
	for i := 0; i < 8; i++ {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		nd := filepath.Dir(dir)
		if nd == dir {
			break
		}
		dir = nd
	}
	panic("找不到 go.mod")
}

var repoRoot string

func p(rel string) string { return filepath.Join(repoRoot, filepath.FromSlash(rel)) }

// ---------------------------------------------------------------- 解码

func decodeRaw(ts string) ([]byte, int, float64, error) {
	// 口径：先 setsar=1 归一化样本宽高比，再等比缩放补黑边（与 S2 上线口径一致）。
	vf := fmt.Sprintf("setsar=1,scale=%d:%d:force_original_aspect_ratio=decrease,"+
		"pad=%d:%d:(ow-iw)/2:(oh-ih)/2:color=black,format=gray", thumbW, thumbH, thumbW, thumbH)
	args := []string{"-hide_banner", "-v", "error", "-i", ts, "-map", "0:v:0", "-an",
		"-vf", vf}
	args = append(args, fpsArgs()...)
	args = append(args, "-f", "rawvideo", "pipe:1")
	cmd := exec.Command(ffmpegPath, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, 0, 0, fmt.Errorf("ffmpeg: %v %s", err, strings.TrimSpace(stderr.String()))
	}
	fps := probeFPS(ts)
	return out, len(out) / npx, fps, nil
}

// fpsArgs 本机 ffmpeg 是 2018 年的 4.x 静态构建（没有 -fps_mode），用 -vsync 0 保证一帧进一帧出。
var (
	fpsArgsOnce sync.Once
	fpsArgsOut  []string
)

func fpsArgs() []string {
	fpsArgsOnce.Do(func() {
		out, err := exec.Command(ffmpegPath, "-hide_banner", "-version").Output()
		if err == nil {
			// "ffmpeg version N-92722-gf22fcd4483 ..." / "ffmpeg version 5.1.2 ..."
			fields := strings.Fields(string(out))
			if len(fields) > 2 {
				v := strings.TrimPrefix(fields[2], "n")
				if i := strings.IndexAny(v, ".-"); i > 0 {
					v = v[:i]
				}
				if major, e := strconv.Atoi(v); e == nil && major >= 5 {
					fpsArgsOut = []string{"-fps_mode", "passthrough"}
					return
				}
			}
		}
		fpsArgsOut = []string{"-vsync", "0"}
	})
	return fpsArgsOut
}

func probeFPS(ts string) float64 {
	cmd := exec.Command(ffprobePath, "-v", "error", "-select_streams", "v:0",
		"-show_entries", "stream=avg_frame_rate,r_frame_rate", "-of", "json", ts)
	out, err := cmd.Output()
	if err != nil {
		return 0
	}
	var info struct {
		Streams []struct {
			Avg string `json:"avg_frame_rate"`
			R   string `json:"r_frame_rate"`
		} `json:"streams"`
	}
	if json.Unmarshal(out, &info) != nil || len(info.Streams) == 0 {
		return 0
	}
	if v := rat(info.Streams[0].Avg); v > 0 {
		return v
	}
	return rat(info.Streams[0].R)
}

func rat(s string) float64 {
	parts := strings.Split(strings.TrimSpace(s), "/")
	if len(parts) != 2 {
		v, _ := strconv.ParseFloat(strings.TrimSpace(s), 64)
		return v
	}
	a, _ := strconv.ParseFloat(parts[0], 64)
	b, _ := strconv.ParseFloat(parts[1], 64)
	if b == 0 {
		return 0
	}
	return a / b
}

// ---------------------------------------------------------------- 像素分析

func frame(frames []byte, i int) []byte { return frames[i*npx : (i+1)*npx] }

func mad(a, b []byte) float64 {
	s := 0
	for i := range a {
		d := int(a[i]) - int(b[i])
		if d < 0 {
			d = -d
		}
		s += d
	}
	return float64(s) / float64(len(a))
}

// frameDeltas 相邻帧平均绝对差（块内切点检测）。
func frameDeltas(frames []byte, n int) []float64 {
	out := make([]float64, n-1)
	for i := 1; i < n; i++ {
		out[i-1] = mad(frame(frames, i-1), frame(frames, i))
	}
	return out
}

// cuts 返回块内切点的「新镜头首帧号」（delta[i] 是帧 i 与 i+1 之差 → 切点帧号 = i+1），
// 规则：delta 超过「中位数 + k*MAD 尺度」且不低于 floor。
func cuts(deltas []float64, k, floor float64) []int {
	if len(deltas) == 0 {
		return nil
	}
	sorted := append([]float64(nil), deltas...)
	sort.Float64s(sorted)
	med := sorted[len(sorted)/2]
	dev := make([]float64, len(sorted))
	for i, v := range sorted {
		dev[i] = math.Abs(v - med)
	}
	sort.Float64s(dev)
	scale := dev[len(dev)/2] * 1.4826 // 稳健标准差
	thr := med + k*scale
	if thr < floor {
		thr = floor
	}
	out := []int{}
	for i, v := range deltas {
		if v >= thr {
			out = append(out, i+1) // 新镜头从 i+1 帧开始
		}
	}
	return out
}

// alignRange 把模板密帧逐帧在块内找 argmin，返回：
// 对齐块的帧区间（模板帧 t → 块帧 bestj[t]），偏移众数与逐帧分数。
type alignRes struct {
	TplFrames    int                `json:"tpl_frames"`
	BlockFrames  int                `json:"block_frames"`
	Aligned      [][2]int           `json:"aligned_tpl_block_pairs"` // [tplFrame, blockFrame] 每段首尾
	OffsetMode   int                `json:"offset_mode"`
	OffsetCounts map[int]int        `json:"offset_counts"`
	LowCount     int                `json:"low_count"`
	Best         []float64          `json:"-"` // 每模板帧的最佳分
	BestJ        []int              `json:"-"`
	BlockLowTpl  []int              `json:"-"` // 分数 ≤ thr 的模板帧
	Thr          float64            `json:"thr"`
	BodyHeadMax  float64            `json:"body_head_max_score"`
	BodyTailMax  float64            `json:"body_tail_max_score"`
	BodyQuant    map[string]float64 `json:"body_score_quantiles"`
}

func alignTpl(tplFrames []byte, nt int, block []byte, nb int, thr float64) *alignRes {
	res := &alignRes{TplFrames: nt, BlockFrames: nb, Thr: thr, OffsetCounts: map[int]int{}}
	res.Best = make([]float64, nt)
	res.BestJ = make([]int, nt)
	for t := 0; t < nt; t++ {
		tf := frame(tplFrames, t)
		best, bestj := math.MaxFloat64, -1
		for j := 0; j < nb; j++ {
			d := mad(tf, frame(block, j))
			if d < best {
				best, bestj = d, j
			}
		}
		res.Best[t], res.BestJ[t] = best, bestj
		if best <= thr {
			res.BlockLowTpl = append(res.BlockLowTpl, t)
			res.OffsetCounts[bestj-t]++
		}
	}
	res.LowCount = len(res.BlockLowTpl)
	if res.LowCount > 0 {
		// 对齐段：模板帧低分区间，块帧为对应 bestj 的范围（可能有 ±2 帧漂移）
		first, last := res.BlockLowTpl[0], res.BlockLowTpl[len(res.BlockLowTpl)-1]
		bmin, bmax := nb, -1
		for _, t := range res.BlockLowTpl {
			if res.BestJ[t] < bmin {
				bmin = res.BestJ[t]
			}
			if res.BestJ[t] > bmax {
				bmax = res.BestJ[t]
			}
		}
		res.Aligned = [][2]int{{first, bmin}, {last, bmax}}
		bestN, bestCnt := 0, -1
		for off, c := range res.OffsetCounts {
			if c > bestCnt || (c == bestCnt && off < bestN) {
				bestN, bestCnt = off, c
			}
		}
		res.OffsetMode = bestN
		res.BodyHeadMax = maxOr(res.Best[:first], 0)
		if last+1 < nt {
			res.BodyTailMax = maxOr(res.Best[last+1:], 0)
		}
	}
	// 正片余量分位：未被判定为广告的模板帧（块侧）最佳分分布
	body := []float64{}
	if res.LowCount == 0 {
		body = append(body, res.Best...)
	} else {
		first, last := res.BlockLowTpl[0], res.BlockLowTpl[len(res.BlockLowTpl)-1]
		for t, v := range res.Best {
			if t < first || t > last {
				body = append(body, v)
			}
		}
	}
	res.BodyQuant = quantiles(body)
	return res
}

func maxOr(v []float64, def float64) float64 {
	if len(v) == 0 {
		return def
	}
	m := v[0]
	for _, x := range v[1:] {
		if x > m {
			m = x
		}
	}
	return m
}

func quantiles(v []float64) map[string]float64 {
	out := map[string]float64{}
	if len(v) == 0 {
		return out
	}
	s := append([]float64(nil), v...)
	sort.Float64s(s)
	pick := func(q float64) float64 {
		i := int(math.Round(q * float64(len(s)-1)))
		return math.Round(s[i]*1000) / 1000
	}
	for _, q := range []struct {
		n string
		q float64
	}{{"p0", 0}, {"p5", .05}, {"p25", .25}, {"p50", .5}, {"p75", .75}, {"p90", .9}, {"p95", .95}, {"p100", 1}} {
		out[q.n] = pick(q.q)
	}
	out["n"] = float64(len(s))
	return out
}

// ---------------------------------------------------------------- 模板

type tplSample struct {
	Time  float64 `json:"time"`
	Thumb []byte  `json:"thumb"`
}

type adTemplateJSON struct {
	ID          string      `json:"id"`
	Version     int         `json:"version"`
	Width       int         `json:"width"`
	Height      int         `json:"height"`
	FrameCount  int         `json:"frame_count"`
	FPS         float64     `json:"fps"`
	Duration    float64     `json:"duration"`
	SampleEvery float64     `json:"sample_every"`
	Samples     []tplSample `json:"samples"`
	Dense       []tplSample `json:"dense,omitempty"`
	FrameDiff   float64     `json:"max_mean_diff"`
	CreatedAt   string      `json:"created_at"`
}

func buildTpl(spec tplSpec, frames []byte, fps float64) (*adTemplateJSON, error) {
	n := (len(frames)) / npx
	if spec.Hi <= 0 || spec.Hi > n {
		return nil, fmt.Errorf("%s: 区间 [%d,%d) 超出 %d 帧", spec.ID, spec.Lo, spec.Hi, n)
	}
	if fps <= 0 {
		fps = spec.FPS
	}
	step := 5 // 与线上 templateSampleStep 一致
	samples := []tplSample{}
	for i := spec.Lo; i < spec.Hi; i += step {
		samples = append(samples, tplSample{Time: float64(i-spec.Lo) / fps,
			Thumb: append([]byte(nil), frame(frames, i)...)})
	}
	// 逐帧密帧：只服务延展阶段（v2 起线上也这么存）
	dense := make([]tplSample, 0, spec.Hi-spec.Lo)
	for i := spec.Lo; i < spec.Hi; i++ {
		dense = append(dense, tplSample{Time: float64(i-spec.Lo) / fps,
			Thumb: append([]byte(nil), frame(frames, i)...)})
	}
	return &adTemplateJSON{
		ID: spec.ID, Version: 1, Width: thumbW, Height: thumbH,
		FrameCount: spec.Hi - spec.Lo, FPS: fps,
		Duration:    math.Round(float64(spec.Hi-spec.Lo)/fps*1000) / 1000,
		SampleEvery: math.Round(float64(step)/fps*1000) / 1000,
		Samples:     samples, Dense: dense, CreatedAt: "s0truth",
	}, nil
}

// ---------------------------------------------------------------- main

type blockOut struct {
	ID        string    `json:"id"`
	Source    string    `json:"source"`
	Label     string    `json:"label"`
	TS        string    `json:"ts"`
	Frames    int       `json:"frames"`
	FPS       float64   `json:"fps"`
	RawFile   string    `json:"raw_file"`
	Truth     [][2]int  `json:"truth_spans"`
	TruthSrc  string    `json:"truth_provenance"`
	Cuts      []int     `json:"cuts"`
	CutScores []float64 `json:"cut_deltas"`
	Align     *alignRes `json:"align,omitempty"`
	SelfCutAd [][2]int  `json:"cut_derived_ad_spans"`
	Notes     []string  `json:"notes,omitempty"`
}

func main() {
	only := flag.String("only", "", "只处理某个块 ID")
	flag.Parse()
	repoRoot = root()

	tsDir := p("benchdata/s0/ts")
	rawDir := p("benchdata/s0/blocks")
	tplDir := p("benchdata/s0/tpl")
	dataDir := p("docs/range-clean/verify/s0/data")
	for _, d := range []string{tsDir, rawDir, tplDir, dataDir} {
		if err := os.MkdirAll(d, 0755); err != nil {
			panic(err)
		}
	}

	// 块矩阵：A 三块 + B 一块广告块 + B 七块正片 + 第三片一块广告块 + 第三片八块正片。
	bSrcDir := "benchdata/srcB"
	bSeg := func(from, to int) []string {
		out := []string{}
		for i := from; i <= to; i++ {
			out = append(out, fmt.Sprintf("%s/seg%04d.ts", bSrcDir, i))
		}
		return out
	}
	fBlk := func(name string) string { return "benchdata/qcb_r2/film3blk/" + name }

	blocks := []blockSpec{
		{ID: "A0", Source: "A", Label: "ad", TS: "docs/range-clean/bench/exp3/block0_150-151.ts", TplID: "tplA",
			Provenance: "captain ad-interval.json: 对齐区间模板[144,639]↔块[194,687]，r2 切点 144/640；本块是模板学习源（in-sample）"},
		{ID: "A1", Source: "A", Label: "ad", TS: "docs/range-clean/bench/exp3/block1_450-452.ts", TplID: "tplA",
			Provenance: "captain ad-interval.json: 偏移恒 +50，块[194,687]；r2 切点 194/690 → 真值 [194,690)"},
		{ID: "A2", Source: "A", Label: "body", TS: "docs/range-clean/bench/exp3/block2_572-582.ts", TplID: "tplA",
			Provenance: "r2 §5.5：全块对模板最佳分 32.216（>8），无对齐区间 → 正片块"},
		{ID: "B_ad", Source: "B", Label: "ad", Parts: bSeg(142, 149), TplID: "tplB",
			TruthAll:   true,
			Provenance: "data/marks.json 人工标注 142–147 为 ad；r2 §5.4 NAL 核查 148/149 为无 SPS 的续段 → 整块（142–149）为广告；模板只能从标注到的 142–147 学习"},
		{ID: "B_b1", Source: "B", Label: "body", Parts: bSeg(2, 7), TplID: "tplB"},
		{ID: "B_b14", Source: "B", Label: "body", Parts: bSeg(136, 141), TplID: "tplB"},
		{ID: "B_b16", Source: "B", Label: "body", Parts: bSeg(150, 155), TplID: "tplB"},
		{ID: "B_b21", Source: "B", Label: "body", Parts: bSeg(184, 203), TplID: "tplB"},
		{ID: "B_b31", Source: "B", Label: "body", Parts: bSeg(287, 304), TplID: "tplB"},
		{ID: "B_b47", Source: "B", Label: "body", Parts: bSeg(463, 477), TplID: "tplB"},
		{ID: "B_b56", Source: "B", Label: "body", Parts: bSeg(556, 573), TplID: "tplB"},
		{ID: "F_ad", Source: "F", Label: "ad", TS: fBlk("blk_0157-0164.ts"), TplID: "tplF", TruthAll: true,
			Provenance: "data/marks.json 人工标注 157–164 全为 ad；r2 img/film3_ad_157-164.png 复核"},
		{ID: "F_b01", Source: "F", Label: "body", TS: fBlk("blk_0001-0004.ts"), TplID: "tplF"},
		{ID: "F_b22", Source: "F", Label: "body", TS: fBlk("blk_0022-0024.ts"), TplID: "tplF"},
		{ID: "F_b32", Source: "F", Label: "body", TS: fBlk("blk_0032-0032.ts"), TplID: "tplF"},
		{ID: "F_b53", Source: "F", Label: "body", TS: fBlk("blk_0053-0060.ts"), TplID: "tplF"},
		{ID: "F_b125", Source: "F", Label: "body", TS: fBlk("blk_0125-0125.ts"), TplID: "tplF"},
		{ID: "F_b214", Source: "F", Label: "body", TS: fBlk("blk_0214-0214.ts"), TplID: "tplF"},
		{ID: "F_b301", Source: "F", Label: "body", TS: fBlk("blk_0301-0304.ts"), TplID: "tplF"},
		{ID: "F_b338", Source: "F", Label: "body", TS: fBlk("blk_0338-0345.ts"), TplID: "tplF"},
		{ID: "F_b632", Source: "F", Label: "body", TS: fBlk("blk_0632-0633.ts"), TplID: "tplF"},
	}

	// 1) 解码全部块
	type decoded struct {
		frames []byte
		n      int
		fps    float64
	}
	framesByID := map[string]decoded{}
	outs := []*blockOut{}
	for _, b := range blocks {
		if *only != "" && b.ID != *only {
			continue
		}
		tsPath := ""
		if len(b.Parts) > 0 {
			tsPath = filepath.Join(tsDir, b.ID+".ts")
			if err := concatFiles(b.Parts, tsPath); err != nil {
				panic(err)
			}
		} else {
			tsPath = p(b.TS)
		}
		frames, n, fps, err := decodeRaw(tsPath)
		if err != nil {
			fmt.Printf("!! %s 解码失败: %v\n", b.ID, err)
			continue
		}
		rawFile := filepath.Join(rawDir, b.ID+".raw")
		if err := os.WriteFile(rawFile, frames, 0644); err != nil {
			panic(err)
		}
		framesByID[b.ID] = decoded{frames: frames, n: n, fps: fps}
		deltas := []float64{}
		if n > 1 {
			deltas = frameDeltas(frames, n)
		}
		cs := cuts(deltas, 6.0, 18.0)
		csScore := make([]float64, len(cs))
		for i, c := range cs {
			if c-1 >= 0 && c-1 < len(deltas) {
				csScore[i] = math.Round(deltas[c-1]*100) / 100
			}
		}
		outs = append(outs, &blockOut{ID: b.ID, Source: b.Source, Label: b.Label, TS: tsPath,
			Frames: n, FPS: fps, RawFile: relRepo(rawFile), Cuts: cs, CutScores: csScore,
			TruthSrc: b.Provenance})
		fmt.Printf("%-8s %4d 帧 %6.3ffps cuts=%v\n", b.ID, n, fps, cs)
	}

	// 2) 模板：tplA 来自 A0[144,640)（干净模板，来源=人工标注的广告区间），tplB 来自 B_ad 前 n(142..147) 帧，
	//    tplF 来自 F_ad 全部 458 帧。
	tplSpecs := []tplSpec{
		{ID: "tplA", BlockFrom: "A0", Lo: 144, Hi: 640, FPS: 25,
			Note: "A0 干净广告区间 [144,640)：496 帧 / 19.84s（captain + r2 双方对齐结果）"},
		{ID: "tplB", Parts: bSeg(142, 147), Lo: 0, Hi: -1, FPS: 30,
			Note: "B_ad 人工标注 142–147 共 360 帧（30fps）"},
		{ID: "tplF", BlockFrom: "F_ad", Lo: 0, Hi: -1, FPS: 30,
			Note: "F_ad 人工标注 157–164 共 458 帧（30fps）"},
	}
	tplFrames := map[string][]byte{}
	for _, sp := range tplSpecs {
		var d decoded
		if len(sp.Parts) > 0 {
			tsPath := filepath.Join(tsDir, "tpl_"+sp.ID+".ts")
			if err := concatFiles(sp.Parts, tsPath); err != nil {
				panic(err)
			}
			frames, n, fps, err := decodeRaw(tsPath)
			if err != nil {
				fmt.Printf("!! 模板 %s 源解码失败: %v\n", sp.ID, err)
				continue
			}
			d = decoded{frames: frames, n: n, fps: fps}
		} else {
			dd, ok := framesByID[sp.BlockFrom]
			if !ok {
				fmt.Printf("!! 模板 %s 缺源块 %s（用 -only 时正常）\n", sp.ID, sp.BlockFrom)
				continue
			}
			d = dd
		}
		hi := sp.Hi
		if hi <= 0 {
			hi = d.n
		}
		tpl, err := buildTpl(tplSpec{ID: sp.ID, Lo: sp.Lo, Hi: hi, FPS: sp.FPS}, d.frames, d.fps)
		if err != nil {
			panic(err)
		}
		b, _ := json.MarshalIndent(tpl, "", "  ")
		out := filepath.Join(tplDir, sp.ID+".json")
		if err := os.WriteFile(out, b, 0644); err != nil {
			panic(err)
		}
		tplFrames[sp.ID] = denseRange(d.frames, sp.Lo, hi)
		fmt.Printf("模板 %-5s %4d 帧 %5.3fs samples=%d -> %s\n", sp.ID, tpl.FrameCount, tpl.Duration,
			len(tpl.Samples), relRepo(out))
	}

	// 3) 对齐 + 真值
	for _, o := range outs {
		b := findBlock(blocks, o.ID)
		if b == nil || b.TplID == "" {
			continue
		}
		d := framesByID[o.ID]
		if b.TruthAll {
			// 人工标注已判定整块都是广告：不需要再用对齐推导
			o.Truth = [][2]int{{0, d.n}}
			o.TruthSrc = strings.TrimSpace(o.TruthSrc + " | 整块广告（人工标注）")
			fmt.Printf("%-8s 整块广告真值=%v\n", o.ID, o.Truth)
			continue
		}
		tf, ok := tplFrames[b.TplID]
		if !ok {
			continue
		}
		al := alignTpl(tf, len(tf)/npx, d.frames, d.n, 8.0)
		o.Align = al
		// 切点派生区间：把对齐区间吸附到最近切点（±8 帧）
		if al.LowCount > 0 {
			lo, hi := al.Aligned[0][1], al.Aligned[1][1]+1
			lo = snapCut(o.Cuts, lo, 8, 0)
			hi = snapCut(o.Cuts, hi, 8, d.n)
			o.SelfCutAd = [][2]int{{lo, hi}}
			o.Truth = [][2]int{{lo, hi}}
			o.TruthSrc = strings.TrimSpace(o.TruthSrc + " | 对齐+切点派生")
		} else {
			o.SelfCutAd = nil
			o.Truth = nil
			o.TruthSrc = strings.TrimSpace(o.TruthSrc + " | 无对齐区间 → 无广告")
		}
		fmt.Printf("%-8s 对齐低分帧 %3d 偏移众数 %+d 派生区间=%v 真值=%v\n",
			o.ID, al.LowCount, al.OffsetMode, o.SelfCutAd, o.Truth)
	}

	doc := map[string]any{
		"note": "S0 帧级真值，第三方 ffmpeg(setsar=1) 解码 + 像素对角线 + 块内切点派生；不含被测代码的任何输出",
		"caliber": map[string]string{
			"decode_vf":   "setsar=1,scale=32:18:force_original_aspect_ratio=decrease,pad=32:18,format=gray",
			"sample_step": "5 帧（与线上 templateSampleStep 一致）",
			"align_thr":   "8.0（只用于定位区间，不参与检测）",
		},
		"blocks": outs,
	}
	b, _ := json.MarshalIndent(doc, "", "  ")
	truthPath := filepath.Join(dataDir, "truth.json")
	if err := os.WriteFile(truthPath, b, 0644); err != nil {
		panic(err)
	}
	fmt.Printf("\n真值 -> %s\n", relRepo(truthPath))
}

// segFramesB 估算 B_ad 前 6 段（142–147）的帧数：用各段 Dur × fps 累加并对齐到检测到的切点。
func segFramesB(from, to int, frames []byte, n int) int {
	// 用块内切点找到 6 段的边界：按 dur 比例最接近的切点。
	durs := []float64{2.033333, 2.0, 2.066667, 2.0, 1.933333, 1.833333}
	total := 0.0
	for _, d := range durs {
		total += d
	}
	fps := 30.0
	want := int(math.Round(total * fps))
	if want >= n {
		return n
	}
	// 吸附到最近的强力切点
	deltas := frameDeltas(frames, n)
	best, bestD := want, math.MaxFloat64
	for i := want - 12; i <= want+12; i++ {
		if i <= 0 || i >= n {
			continue
		}
		// 切点强度：i 处的 delta 越大越可能是段边界
		s := deltas[i-1]
		if s > 20 && math.Abs(float64(i-want)) < bestD {
			bestD, best = math.Abs(float64(i-want)), i
		}
	}
	return best
}

func snapCut(cs []int, v, tol, def int) int {
	best, bestD := def, tol+1
	for _, c := range cs {
		d := abs(c - v)
		if d < bestD {
			bestD, best = d, c
		}
	}
	if bestD > tol {
		return v
	}
	return best
}

func abs(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

func denseRange(frames []byte, lo, hi int) []byte {
	return append([]byte(nil), frames[lo*npx:hi*npx]...)
}

func findBlock(bs []blockSpec, id string) *blockSpec {
	for i := range bs {
		if bs[i].ID == id {
			return &bs[i]
		}
	}
	return nil
}

func concatFiles(parts []string, out string) error {
	if st, err := os.Stat(out); err == nil && st.Size() > 0 {
		return nil // 已存在就不重写（拼接结果与顺序一一对应）
	}
	var buf bytes.Buffer
	for _, rel := range parts {
		b, err := os.ReadFile(p(rel))
		if err != nil {
			return fmt.Errorf("读 %s: %w", rel, err)
		}
		buf.Write(b)
	}
	return os.WriteFile(out, buf.Bytes(), 0644)
}

func relRepo(abs string) string {
	r, err := filepath.Rel(repoRoot, abs)
	if err != nil {
		return abs
	}
	return filepath.ToSlash(r)
}

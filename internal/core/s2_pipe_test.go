package core

// S2 实验台：验证「一次 pipe 拼接解码 + setsar=1 + TS 位帧数/帧率」与逐段基线的等价性并计时。
//
//	go test ./internal/core -run 'TestS2' -v -timeout 1800s
//	QCB_S2_LABEL=before|after   产物目录（docs/range-clean/bench/s2/<label>/）
//	QCB_S2_ROUNDS=3             端到端轮数
//
// 只读 benchdata/ 里已落盘的段；不访问真实网络（除 TestS2ColdAttribution）。

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// s2WorksetSegs 是 perf-report §4.1 的 16 段工作集（3 个候选块）。
func s2WorksetSegs(c *bxFilmCorpus) []int {
	out := []int{}
	for _, b := range bxCandidateBlocksFor(c) {
		for i := b[0]; i <= b[1]; i++ {
			out = append(out, c.Segs[i].Idx)
		}
	}
	return out
}

// bxCandidateBlocksFor 由 Segment 序列（而不是 corpus）算候选块，避免依赖测试里的同名 helper 语义。
func bxCandidateBlocksFor(c *bxFilmCorpus) [][2]int {
	segs := make([]Segment, len(c.Segs))
	for i, s := range c.Segs {
		segs[i] = Segment{Idx: s.Idx, Dur: s.Dur, Disc: s.Disc, DiscPair: s.DiscPair}
	}
	raw := shortDiscBlocks(segs, rangeMaxBlockSec)
	out := make([][2]int, len(raw))
	for i, b := range raw {
		out[i] = [2]int{b.Start, b.End}
	}
	return out
}

func s2FileFor(t *testing.T, c *bxFilmCorpus, idx int) string {
	t.Helper()
	for _, s := range c.Segs {
		if s.Idx == idx && s.File != "" {
			return filepath.Join(bxDir(t, "srcA"), s.File)
		}
	}
	return ""
}

// ---------------------------------------------------------------- 1. TS 位信号 vs ffprobe

func TestS2ProbeParity(t *testing.T) {
	c := bxLoadCorpus(t, "A")
	outDir := bxOut(t, "s2")
	rows := []map[string]any{}
	maxFrameDiff := 0
	maxFPSDiff := 0.0
	for _, idx := range s2WorksetSegs(c) {
		path := s2FileFor(t, c, idx)
		if path == "" {
			continue
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		st := time.Now()
		pr := probeTSStream(raw)
		goMs := float64(time.Since(st).Microseconds()) / 1000
		probeFPS, err := probeFPSFile(path)
		if err != nil {
			t.Fatalf("ffprobe fps %s: %v", path, err)
		}
		st = time.Now()
		ffFrames, err := probeFrameCount(path)
		ffMs := float64(time.Since(st).Microseconds()) / 1000
		if err != nil {
			t.Fatalf("ffprobe count_frames %s: %v", path, err)
		}
		row := map[string]any{
			"seg": idx, "bytes": len(raw), "codec": pr.Codec,
			"go_ms": goMs, "probe_ms": 0.0, "go_frames": pr.Frames,
			"ffprobe_frames": ffFrames, "ffprobe_count_ms": ffMs,
			"go_fps_sps": pr.FPSFromSPS, "go_fps_dts": pr.FPSFromDTS, "ffprobe_fps": probeFPS,
			"keyframes": pr.Keyframes, "width": pr.Width, "height": pr.Height,
		}
		if d := pr.Frames - ffFrames; d != 0 {
			row["frame_diff"] = d
			if d < 0 {
				d = -d
			}
			if d > maxFrameDiff {
				maxFrameDiff = d
			}
		}
		fps := pr.FPS()
		if d := fps - probeFPS; d > 0.001 || d < -0.001 {
			row["fps_diff"] = d
			if d < 0 {
				d = -d
			}
			if d > maxFPSDiff {
				maxFPSDiff = d
			}
		}
		rows = append(rows, row)
		t.Logf("段 %-4d %-5s %7dB go=%6.2fms frames go/ffprobe=%d/%d  fps sps/dts/ffprobe=%.3f/%.3f/%.3f  %dx%d",
			idx, pr.Codec, len(raw), goMs, pr.Frames, ffFrames, pr.FPSFromSPS, pr.FPSFromDTS, probeFPS, pr.Width, pr.Height)
	}
	bxWriteJSON(t, filepath.Join(outDir, "probe_parity.json"), rows)
	if maxFrameDiff != 0 {
		t.Errorf("TS 位数帧与 ffprobe -count_frames 有差异，最大 %d 帧", maxFrameDiff)
	}
	if maxFPSDiff > 0.001 {
		t.Errorf("TS 位帧率与 ffprobe 有差异，最大 %.4f", maxFPSDiff)
	}
}

// ---------------------------------------------------------------- 2. 三种解码模式：逐字节与耗时

func TestS2DecodeModes(t *testing.T) {
	c := bxLoadCorpus(t, "A")
	outDir := bxOut(t, "s2")
	blocks := bxCandidateBlocksFor(c)
	n := templateThumbW * templateThumbH
	type blockData struct {
		segs  []Segment
		raws  [][]byte
		idxes []int
		base  []byte // 逐段基线
		count int
	}
	all := make([]*blockData, 0, len(blocks))
	for _, b := range blocks {
		bd := &blockData{}
		for i := b[0]; i <= b[1]; i++ {
			path := s2FileFor(t, c, c.Segs[i].Idx)
			if path == "" {
				continue
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("read %s: %v", path, err)
			}
			bd.segs = append(bd.segs, Segment{Idx: c.Segs[i].Idx, Dur: c.Segs[i].Dur, Name: c.Segs[i].File})
			bd.raws = append(bd.raws, raw)
			bd.idxes = append(bd.idxes, c.Segs[i].Idx)
		}
		if len(bd.raws) == 0 {
			continue
		}
		all = append(all, bd)
	}
	if len(all) == 0 {
		t.Fatal("benchdata/srcA 缺段文件")
	}

	// ---- 逐段基线（现网 readRangeBlock 的等价流程：每段 ffprobe + 每段 ffmpeg）
	type modeRes struct {
		Mode    string  `json:"mode"`
		WallMs  float64 `json:"wall_ms"`
		ProcCnt int     `json:"processes"`
		Frames  int     `json:"frames"`
		Equals  string  `json:"equals_baseline"`
		MaxDiff int     `json:"max_abs_diff"`
	}
	res := []modeRes{}
	sumBase := 0
	baseProcs := 0
	baseStart := time.Now()
	for _, bd := range all {
		segStart := time.Now()
		for _, raw := range bd.raws {
			frames, count, _, err := extractVideoFrames(raw)
			if err != nil {
				t.Fatalf("基线解码失败: %v", err)
			}
			baseProcs += 2 // 每段一个 ffprobe + 一个 ffmpeg
			bd.base = append(bd.base, frames...)
			bd.count += count
		}
		sumBase += bd.count
		t.Logf("基线块 %v: %d 段 %d 帧，%.1fms（逐段 ffprobe+ffmpeg）",
			bd.idxes, len(bd.raws), bd.count, msF(time.Since(segStart)))
	}
	baseWall := msF(time.Since(baseStart))

	// ---- 方案 A：每块一次 pipe + setsar=1
	startA := time.Now()
	procA := 0
	aOK := true
	maxDiffA := 0
	for _, bd := range all {
		ctx, cancel := context.WithTimeout(context.Background(), decodeTimeout(len(bd.raws)))
		frames, err := decodeThumbFramesPipe(ctx, bd.raws)
		cancel()
		procA++
		if err != nil {
			t.Fatalf("方案A 解码失败: %v", err)
		}
		got := len(frames) / n
		if got != bd.count {
			t.Errorf("方案A 帧数不一致  got %d want %d", got, bd.count)
			aOK = false
		}
		d := s2MaxDiff(bd.base, frames)
		if d > maxDiffA {
			maxDiffA = d
		}
		if len(bd.base) != len(frames) || d != 0 {
			aOK = false
		}
	}
	wallA := msF(time.Since(startA))
	res = append(res, modeRes{Mode: "A_perBlockPipe_setsar", WallMs: wallA, ProcCnt: procA, Frames: sumBase, Equals: fmt.Sprint(aOK), MaxDiff: maxDiffA})

	// ---- 方案 B：全部候选块一次 pipe + setsar=1
	parts := [][]byte{}
	want := 0
	for _, bd := range all {
		parts = append(parts, bd.raws...)
		want += bd.count
	}
	startB := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), decodeTimeout(len(parts)))
	allFrames, err := decodeThumbFramesPipe(ctx, parts)
	cancel()
	wallB := msF(time.Since(startB))
	if err != nil {
		t.Fatalf("方案B 解码失败: %v", err)
	}
	bOK := len(allFrames)/n == want
	maxDiffB := 0
	off := 0
	for _, bd := range all {
		slice := allFrames[off*n : (off+bd.count)*n]
		d := s2MaxDiff(bd.base, slice)
		if d > maxDiffB {
			maxDiffB = d
		}
		if d != 0 {
			bOK = false
		}
		off += bd.count
	}
	res = append(res, modeRes{Mode: "B_allBlocksPipe_setsar", WallMs: wallB, ProcCnt: 1, Frames: len(allFrames) / n, Equals: fmt.Sprint(bOK), MaxDiff: maxDiffB})

	// ---- 对照：每块一次 pipe 但【不】加 setsar（复现报告 §4.1 观察到的第 3 块像素漂移）
	startNS := time.Now()
	nsDiff := 0
	nsFrames := 0
	nsFirstDiff := -1
	for _, bd := range all {
		ctx2, cancel2 := context.WithTimeout(context.Background(), decodeTimeout(len(bd.raws)))
		frames, err := s2DecodePipeWithFilter(ctx2, bd.raws, thumbVideoFilterBase())
		cancel2()
		if err != nil {
			t.Fatalf("无 setsar 解码失败: %v", err)
		}
		nsFrames += len(frames) / n
		if d := s2MaxDiff(bd.base, frames); d > nsDiff {
			nsDiff = d
		}
		if d, first := s2FirstDiff(bd.base, frames); d > 0 && nsFirstDiff < 0 {
			nsFirstDiff = first
		}
	}
	wallNS := msF(time.Since(startNS))
	res = append(res, modeRes{Mode: "A_perBlockPipe_noSetsar", WallMs: wallNS, ProcCnt: len(all), Frames: nsFrames,
		Equals: fmt.Sprint(nsDiff == 0), MaxDiff: nsDiff})

	// ---- 对照：全部候选块一次 pipe 但【不】加 setsar（报告 §4.1 观察到的现象就出在这里）
	startNS2 := time.Now()
	ctx3, cancel3 := context.WithTimeout(context.Background(), decodeTimeout(len(parts)))
	framesNoSar, err := s2DecodePipeWithFilter(ctx3, parts, thumbVideoFilterBase())
	cancel3()
	if err != nil {
		t.Fatalf("全片无 setsar 解码失败: %v", err)
	}
	wallNS2 := msF(time.Since(startNS2))
	bNoSarOK := len(framesNoSar)/n == want
	maxDiffNS2 := 0
	firstDiffNS2 := -1
	diffBytesNS2 := 0
	off = 0
	for _, bd := range all {
		slice := framesNoSar[off*n : (off+bd.count)*n]
		if d := s2MaxDiff(bd.base, slice); d > maxDiffNS2 {
			maxDiffNS2 = d
		}
		if d, first := s2FirstDiff(bd.base, slice); d > 0 {
			bNoSarOK = false
			if firstDiffNS2 < 0 {
				firstDiffNS2 = off + first
			}
			diffBytesNS2 += s2DiffBytes(bd.base, slice)
		}
		off += bd.count
	}
	res = append(res, modeRes{Mode: "B_allBlocksPipe_noSetsar", WallMs: wallNS2, ProcCnt: 1,
		Frames: len(framesNoSar) / n, Equals: fmt.Sprint(bNoSarOK), MaxDiff: maxDiffNS2})
	t.Logf("全片一次 pipe 无 setsar：首差异帧 %d 差异字节=%d（基线总字节 %d）最大像素差=%d",
		firstDiffNS2, diffBytesNS2, sumBase*n, maxDiffNS2)
	res[len(res)-1].Equals = fmt.Sprintf("%v(首差异帧=%d,差异字节=%d)", bNoSarOK, firstDiffNS2, diffBytesNS2)
	_ = framesNoSar

	// ---- 逐段帧数（TS 位）与解码总帧数的映射校验
	type mapRow struct {
		Block      []int `json:"segs"`
		PipeFrames int   `json:"pipe_frames"`
		SumTS      int   `json:"sum_ts_frames"`
		SumBase    int   `json:"sum_baseline_frames"`
		SegFrames  []int `json:"seg_frames"`
		Exact      bool  `json:"boundary_exact"`
	}
	mapRows := []mapRow{}
	for _, bd := range all {
		sumTS := 0
		sf := []int{}
		for _, raw := range bd.raws {
			pr := probeTSStream(raw)
			sf = append(sf, pr.Frames)
			sumTS += pr.Frames
		}
		mapRows = append(mapRows, mapRow{Block: bd.idxes, PipeFrames: bd.count, SumTS: sumTS, SumBase: bd.count,
			SegFrames: sf, Exact: sumTS == bd.count})
	}

	// ---- 模板分数：基线 vs A/B 是否同分（setsar 是否改变既有模板判定）
	tplScore := []map[string]any{}
	if tb, err := os.ReadFile(filepath.Join(bxRoot(t), "docs", "range-clean", "bench", "ledger", "template_filmA.json")); err == nil {
		var tpl AdTemplate
		if err := json.Unmarshal(tb, &tpl); err == nil {
			fps := 25.0
			off = 0
			for _, bd := range all {
				start, score, ok := MatchAdTemplate(&tpl, allFrames[off*n:(off+bd.count)*n], bd.count, fps)
				s2, sc2, ok2 := MatchAdTemplate(&tpl, bd.base, bd.count, fps)
				tplScore = append(tplScore, map[string]any{
					"segs": bd.idxes, "tpl": tpl.ID,
					"pipe_start": start, "pipe_score": score, "pipe_hit": ok,
					"base_start": s2, "base_score": sc2, "base_hit": ok2,
					"same": start == s2 && ok == ok2 && fmt.Sprintf("%.9f", score) == fmt.Sprintf("%.9f", sc2),
				})
				off += bd.count
				t.Logf("模板分块 %v: 逐段基线 start=%d score=%.6f hit=%v | 一次pipe start=%d score=%.6f hit=%v",
					bd.idxes, s2, sc2, ok2, start, score, ok)
			}
		}
	}

	out := map[string]any{
		"baseline": map[string]any{"mode": "perSeg_ffprobe+ffmpeg", "wall_ms": baseWall,
			"processes": baseProcs, "frames": sumBase},
		"modes": res, "mapping": mapRows,
		"no_setsar_first_diff_frame": nsFirstDiff,
		"allpipe_no_setsar": map[string]any{"first_diff_frame": firstDiffNS2, "diff_bytes": diffBytesNS2,
			"max_abs_diff": maxDiffNS2, "total_bytes": sumBase * n},
		"template_scores": tplScore,
	}
	bxWriteJSON(t, filepath.Join(outDir, "decode_modes.json"), out)
	for _, r := range res {
		t.Logf("%-26s %8.1fms 进程=%d 帧=%d 与基线逐字节相同=%s 最大像素差=%d",
			r.Mode, r.WallMs, r.ProcCnt, r.Frames, r.Equals, r.MaxDiff)
	}
	if !aOK {
		t.Errorf("方案A 与逐段基线不一致")
	}
	if !bOK {
		t.Errorf("方案B 与逐段基线不一致")
	}
	for _, r := range mapRows {
		if !r.Exact {
			t.Errorf("块 %v 的 TS 位帧数之和 %d != 解码帧数 %d（映射不精确）", r.Block, r.SumTS, r.PipeFrames)
		}
	}
}

func s2MaxDiff(a, b []byte) int {
	n := len(a)
	if len(b) < n {
		n = len(b)
	}
	max := 0
	for i := 0; i < n; i++ {
		d := int(a[i]) - int(b[i])
		if d < 0 {
			d = -d
		}
		if d > max {
			max = d
		}
	}
	if len(a) != len(b) {
		return 255
	}
	return max
}

func s2FirstDiff(a, b []byte) (int, int) {
	n := len(a)
	if len(b) < n {
		n = len(b)
	}
	for i := 0; i < n; i++ {
		if a[i] != b[i] {
			return 1, i / (templateThumbW * templateThumbH)
		}
	}
	return 0, -1
}

func s2DiffBytes(a, b []byte) int {
	n := len(a)
	if len(b) < n {
		n = len(b)
	}
	c := 0
	for i := 0; i < n; i++ {
		if a[i] != b[i] {
			c++
		}
	}
	return c
}

func msF(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }

// s2DecodePipeWithFilter 用指定滤镜走 pipe 解码（对照实验用）。
func s2DecodePipeWithFilter(ctx context.Context, parts [][]byte, vf string) ([]byte, error) {
	total := 0
	for _, p := range parts {
		total += len(p)
	}
	buf := make([]byte, 0, total)
	for _, p := range parts {
		buf = append(buf, p...)
	}
	path, err := mediaExecPath("ffmpeg")
	if err != nil {
		return nil, err
	}
	args := []string{"-hide_banner", "-v", "error", "-f", "mpegts", "-i", "pipe:0",
		"-map", "0:v:0", "-an", "-vf", vf}
	args = append(args, videoFPSArgs(path)...)
	args = append(args, "-f", "rawvideo", "pipe:1")
	cmd, err := mediaCommand(ctx, "ffmpeg", args...)
	if err != nil {
		return nil, err
	}
	cmd.Stdin = bytes.NewReader(buf)
	out, err := cmd.Output()
	if err != nil {
		return nil, err
	}
	return out, nil
}

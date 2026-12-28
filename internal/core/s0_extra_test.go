package core

// S0 补充核对（captain 复核后追加的三项）：
//  1) PartialAnchor 在 100–150 帧正片块上的误判率（原来只测了 50–56 帧）
//  2) 逐帧延展（不用 5 帧采样网格）能否把终点误差做到 0 帧、代价多少
//  3) 供 captain 决策用的原始数字落盘（data/extra_checks.json）
//
//	go test ./internal/core -run TestS0ExtraChecks -v -timeout 1800s

import (
	"bytes"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// s0Decode32x18 与 tools/s0truth 同口径解码（setsar=1 在滤镜最前）。
func s0Decode32x18(t *testing.T, ts string) ([]byte, int, float64) {
	t.Helper()
	ff, err := mediaExecPath("ffmpeg")
	if err != nil {
		t.Fatalf("ffmpeg: %v", err)
	}
	vf := fmt.Sprintf("setsar=1,scale=%d:%d:force_original_aspect_ratio=decrease,"+
		"pad=%d:%d:(ow-iw)/2:(oh-ih)/2:color=black,format=gray", templateThumbW, templateThumbH,
		templateThumbW, templateThumbH)
	args := []string{"-hide_banner", "-v", "error", "-i", ts, "-map", "0:v:0", "-an", "-vf", vf}
	args = append(args, videoFPSArgs(ff)...)
	args = append(args, "-f", "rawvideo", "pipe:1")
	cmd := exec.Command(ff, args...)
	var errBuf bytes.Buffer
	cmd.Stderr = &errBuf
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("decode %s: %v %s", ts, err, errBuf.String())
	}
	n := len(out) / (templateThumbW * templateThumbH)
	if n == 0 {
		t.Fatalf("decode %s: 0 帧", ts)
	}
	// 帧率用 ffprobe（只用于模板时间->帧偏移换算）
	fps := 25.0
	pcmd := exec.Command(filepath.Join(filepath.Dir(ff), "ffprobe.exe"), "-v", "error",
		"-select_streams", "v:0", "-show_entries", "stream=avg_frame_rate", "-of", "default=nw=1:nk=1", ts)
	if b, err := pcmd.Output(); err == nil {
		if v := parseRational(string(bytes.TrimSpace(b))); v > 0 {
			fps = v
		}
	}
	return out, n, fps
}

// s0ExtendPerFrame 逐帧延展（模板需带密帧：每帧一个 32x18 缩略图）。
// 返回命中区间 [lo,hi]（闭区间，块帧号）与终止原因。
func s0ExtendPerFrame(dense []byte, frames []byte, frameCount, origin, seedStart int, thr float64) (int, int, string) {
	n := templateThumbW * templateThumbH
	nt := len(dense) / n
	mad := func(tf, bf int) float64 {
		if tf < 0 || tf >= nt || bf < 0 || bf >= frameCount {
			return math.MaxFloat64
		}
		return bxThumbDiff(dense[tf*n:(tf+1)*n], frames[bf*n:(bf+1)*n])
	}
	seed := seedStart - origin // 模板帧号
	if seed < 0 || seed >= nt {
		return -1, -1, "seed_outside_template"
	}
	if mad(seed, seed+origin) > thr {
		return -1, -1, "seed_not_matching"
	}
	lo := seed
	for lo-1 >= 0 && mad(lo-1, lo-1+origin) <= thr {
		lo--
	}
	hi := seed
	for hi+1 < nt && mad(hi+1, hi+1+origin) <= thr {
		hi++
	}
	reason := "score>threshold"
	if lo == 0 && hi == nt-1 {
		reason = "template_edge"
	} else if lo == 0 {
		reason = "lo_template_edge"
	} else if hi == nt-1 {
		reason = "hi_template_edge"
	}
	return lo + origin, hi + origin, reason
}

func TestS0ExtraChecks(t *testing.T) {
	tf := s0LoadTruth(t)
	byID := map[string]s0Block{}
	for _, b := range tf.Blocks {
		byID[b.ID] = b
	}
	rawDir := filepath.Join(bxRoot(t), "benchdata", "s0", "blocks")
	loadRaw := func(id string) []byte {
		b := byID[id]
		p := filepath.Join(rawDir, id+".raw")
		raw, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("读 %s: %v", p, err)
		}
		if len(raw) != b.Frames*templateThumbW*templateThumbH {
			t.Fatalf("%s 帧数异常", id)
		}
		return raw
	}
	tplF := s0Tpl(t, "benchdata/s0/tpl/tplF.json")
	tplA := s0Tpl(t, "benchdata/s0/tpl/tplA.json")

	// ---------- 1) PartialAnchor 在 100–150 帧正片块上的误判 --------------------
	// 第三片的短块分布：单段 2s=50 帧、两段 4s=100 帧、三段 6s=150 帧。
	type shortCase struct {
		ID  string
		TS  string
		Tag string
	}
	cases := []shortCase{
		{"S_50_a", "benchdata/qcb_r2/film3blk/blk_0032-0032.ts", "2s/50 帧"},
		{"S_50_b", "benchdata/qcb_r2/film3blk/blk_0263-0263.ts", "2s/50 帧"},
		{"S_50_c", "benchdata/qcb_r2/film3blk/blk_0337-0337.ts", "2s/50 帧"},
		{"S_50_d", "benchdata/qcb_r2/film3blk/blk_0522-0522.ts", "2s/50 帧"},
		{"S_100_a", "benchdata/qcb_r2/film3blk/blk_0093-0094.ts", "4s/100 帧"},
		{"S_100_b", "benchdata/qcb_r2/film3blk/blk_0193-0194.ts", "4s/100 帧"},
		{"S_100_c", "benchdata/qcb_r2/film3blk/blk_0460-0461.ts", "4s/100 帧"},
		{"S_150_a", "benchdata/qcb_r2/film3blk/blk_0322-0324.ts", "6s/150 帧"},
		{"S_150_b", "benchdata/qcb_r2/film3blk/blk_0480-0482.ts", "6s/150 帧"},
		{"S_150_c", "benchdata/qcb_r2/film3blk/blk_0540-0542.ts", "6s/150 帧"},
	}
	type shortRow struct {
		ID      string  `json:"id"`
		Tag     string  `json:"tag"`
		Frames  int     `json:"frames"`
		FPS     float64 `json:"fps"`
		Partial bool    `json:"partial_anchor"`
		Hit     bool    `json:"hit"`
		Score   float64 `json:"best_score"`
		Votes   int     `json:"votes"`
		Start   int     `json:"start"`
		End     int     `json:"end"`
	}
	rows := []shortRow{}
	for _, partial := range []bool{false, true} {
		for _, c := range cases {
			ts := filepath.Join(bxRoot(t), filepath.FromSlash(c.TS))
			frames, n, fps := s0Decode32x18(t, ts)
			p := DefaultMultiAnchorParams()
			p.PartialAnchor = partial
			p.HitStrideFrames = 5
			p.MinBlockFrames = 20
			pf := s0ParamsForFPS(p, tplF)
			set, err := BuildMultiAnchorSet(tplF, pf)
			if err != nil {
				t.Fatalf("%s: %v", c.ID, err)
			}
			h := DetectMultiAnchor(set, frames, n, fps)
			rows = append(rows, shortRow{ID: c.ID, Tag: c.Tag, Frames: n, FPS: fps, Partial: partial,
				Hit: h.Hit, Score: h.Score, Votes: h.Votes, Start: h.StartFrame, End: h.EndFrame})
			t.Logf("短块 %-8s %-11s 实际 %3d 帧/%2.0ffps partial=%-5v 命中=%-5v 分数=%.2f 区间=[%d,%d)",
				c.ID, c.Tag, n, fps, partial, h.Hit, h.Score, h.StartFrame, h.EndFrame)
		}
	}

	// ---------- 2) 逐帧延展 vs 5 帧采样网格延展 ------------------------------
	a0 := loadRaw("A0")
	a1 := loadRaw("A1")
	framesA0, n0 := a0, byID["A0"].Frames
	framesA1, n1 := a1, byID["A1"].Frames
	// 密帧模板 = A0[144,640) 每一帧（496 帧 × 576B ≈ 286KB）
	npx := templateThumbW * templateThumbH
	dense := append([]byte(nil), framesA0[144*npx:640*npx]...)
	type extRow struct {
		Block      string  `json:"block"`
		Origin     int     `json:"origin"`
		Mode       string  `json:"mode"`
		Start      int     `json:"start"`
		End        int     `json:"end"`
		TruthStart int     `json:"truth_start"`
		TruthEnd   int     `json:"truth_end"`
		StartErr   int     `json:"start_err"`
		EndErr     int     `json:"end_err"`
		USPerBlock float64 `json:"us_per_block"`
		Reason     string  `json:"reason"`
	}
	extRows := []extRow{}
	for _, blk := range []struct {
		ID     string
		Frames []byte
		N      int
		Origin int
		Seed   int
	}{{"A0", framesA0, n0, 144, 144 + 100}, {"A1", framesA1, n1, 194, 194 + 100}} {
		tr := byID[blk.ID].Truth[0]
		// 逐帧延展（20 次取均值，减小计时抖动）
		iter := 20
		start := time.Now()
		lo, hi, reason := 0, 0, ""
		for i := 0; i < iter; i++ {
			lo, hi, reason = s0ExtendPerFrame(dense, blk.Frames, blk.N, blk.Origin, blk.Seed, templateMaxDiff)
		}
		us := float64(time.Since(start).Microseconds()) / float64(iter)
		extRows = append(extRows, extRow{Block: blk.ID, Origin: blk.Origin, Mode: "per_frame",
			Start: lo, End: hi + 1, TruthStart: tr[0], TruthEnd: tr[1],
			StartErr: lo - tr[0], EndErr: hi + 1 - tr[1], USPerBlock: round3(us), Reason: reason})
		t.Logf("%s 逐帧延展：区间 [%d,%d) 真值 [%d,%d) 起点误差 %d 终点误差 %d 耗时 %.1f µs/块（%s）",
			blk.ID, lo, hi+1, tr[0], tr[1], lo-tr[0], hi+1-tr[1], us, reason)

		// 采样网格延展（现方案）：直接用 DetectMultiAnchor 的耗时做对照，单独测延展阶段
		p := s0ParamsForFPS(DefaultMultiAnchorParams(), tplA)
		set, err := BuildMultiAnchorSet(tplA, p)
		if err != nil {
			t.Fatalf("%v", err)
		}
		start = time.Now()
		var h MultiAnchorHit
		for i := 0; i < iter; i++ {
			h = DetectMultiAnchor(set, blk.Frames, blk.N, 25)
		}
		usGrid := float64(time.Since(start).Microseconds()) / float64(iter)
		extRows = append(extRows, extRow{Block: blk.ID, Origin: h.Origin, Mode: "sample_grid",
			Start: h.StartFrame, End: h.EndFrame, TruthStart: tr[0], TruthEnd: tr[1],
			StartErr: h.StartFrame - tr[0], EndErr: h.EndFrame - tr[1], USPerBlock: round3(usGrid),
			Reason: h.Extend.ReasonHi})
		t.Logf("%s 采样网格延展：区间 [%d,%d) 起点误差 %d 终点误差 %d 全程（含命中）耗时 %.1f µs/块",
			blk.ID, h.StartFrame, h.EndFrame, h.StartFrame-tr[0], h.EndFrame-tr[1], usGrid)
	}

	// ---------- 3) 密帧模板的体积代价 --------------------------------------
	storage := map[string]any{
		"dense_template_bytes":  len(dense),
		"sample_template_bytes": len(tplA.Samples) * npx,
		"dense_frames":          len(dense) / npx,
		"sample_count":          len(tplA.Samples),
		"ratio":                 round3(float64(len(dense)) / float64(len(tplA.Samples)*npx)),
	}
	t.Logf("密帧模板 %d 帧 = %.0fKB，采样模板 %d 帧 = %.0fKB，体积比 %.1f×",
		len(dense)/npx, float64(len(dense))/1024, len(tplA.Samples), float64(len(tplA.Samples)*npx)/1024,
		float64(len(dense))/float64(len(tplA.Samples)*npx))

	// ---------- 4) 线上（污染、无 Dense）模板 vs 干净（496 帧、有 Dense）模板的匹配耗时 ----------
	// 解释生产 trace 里「A 片两个候选块 match ≈ 0.1–0.2s」的构成（s12 侧实测 107.9/204.2/130.2ms）。
	shipped := s0Tpl(t, "docs/range-clean/bench/ledger/template_filmA.json")
	type costRow struct {
		Block      string  `json:"block"`
		Template   string  `json:"template"`
		TplFrames  int     `json:"tpl_frames"`
		Anchors    int     `json:"anchors"`
		Samples    int     `json:"samples"`
		Dense      int     `json:"dense_frames"`
		MSPerBlock float64 `json:"ms_per_block"`
		Hit        bool    `json:"hit"`
		Start      int     `json:"start"`
		End        int     `json:"end"`
	}
	costRows := []costRow{}
	for _, tpl := range []*AdTemplate{shipped, tplA} {
		for _, blk := range []struct {
			ID     string
			Frames []byte
			N      int
		}{{"A0", framesA0, n0}, {"A1", framesA1, n1}} {
			set, err := BuildMultiAnchorSet(tpl, DefaultMultiAnchorParams())
			if err != nil {
				t.Fatalf("%v", err)
			}
			iter := 10
			start := time.Now()
			var h MultiAnchorHit
			for i := 0; i < iter; i++ {
				h = DetectMultiAnchor(set, blk.Frames, blk.N, 25)
			}
			ms := float64(time.Since(start).Microseconds()) / float64(iter) / 1000
			costRows = append(costRows, costRow{Block: blk.ID, Template: tpl.ID, TplFrames: tpl.FrameCount,
				Anchors: len(set.Anchors), Samples: len(tpl.Samples), Dense: len(tpl.Dense),
				MSPerBlock: round3(ms), Hit: h.Hit, Start: h.StartFrame, End: h.EndFrame})
		}
	}
	for _, r := range costRows {
		t.Logf("%s × %-18s tpl=%3d帧 anchors=%2d samples=%3d dense=%3d → %6.1fms 命中=%v [%d,%d)",
			r.Block, r.Template, r.TplFrames, r.Anchors, r.Samples, r.Dense, r.MSPerBlock, r.Hit, r.Start, r.End)
	}

	// ---------- 5) 控制变量：同块、同参数，只改一因子（回答「k 是不是跨片常数」「dense 有没有固定成本」） ----------
	// 变量 A：dense=496 vs dense=0（其余完全相同）；变量 B：锚点/样本减半（3s 子模板 / 4s 间隔）。
	noDense := *tplA
	noDense.Dense = nil
	fewAnchors := DefaultMultiAnchorParams()
	fewAnchors.SubLenFrames = SubLenForFPS(3, 25)
	fewAnchors.AnchorStepFrames = SubLenForFPS(4, 25)
	type varRow struct {
		Block      string  `json:"block"`
		Variant    string  `json:"variant"`
		Anchors    int     `json:"anchors"`
		Samples    int     `json:"samples"`
		Dense      int     `json:"dense_frames"`
		MSPerBlock float64 `json:"ms_per_block"`
		US_Extend  float64 `json:"us_extend"`
		Hit        bool    `json:"hit"`
		Start      int     `json:"start"`
		End        int     `json:"end"`
	}
	varRows := []varRow{}
	for _, blk := range []struct {
		ID     string
		Frames []byte
		N      int
	}{{"A0", framesA0, n0}, {"A1", framesA1, n1}} {
		for _, v := range []struct {
			Name   string
			Tpl    *AdTemplate
			Params MultiAnchorParams
		}{
			{"tplA dense=496", tplA, DefaultMultiAnchorParams()},
			{"tplA dense=0（网格延展）", &noDense, DefaultMultiAnchorParams()},
			{"tplA dense=496 少锚点(3s/4s)", tplA, fewAnchors},
		} {
			set, err := BuildMultiAnchorSet(v.Tpl, v.Params)
			if err != nil {
				t.Fatalf("%v", err)
			}
			iter := 20
			st := time.Now()
			var h MultiAnchorHit
			for i := 0; i < iter; i++ {
				h = DetectMultiAnchor(set, blk.Frames, blk.N, 25)
			}
			ms := float64(time.Since(st).Microseconds()) / float64(iter) / 1000
			// 延展阶段单独计时（20 次均值）
			st2 := time.Now()
			for i := 0; i < iter; i++ {
				if v.Params.PerFrameExtend && len(v.Tpl.Dense) > 0 {
					_ = extendIntervalDense(set, blk.Frames, blk.N, 25, h.Origin, set.Anchors[0].OffsetFrames)
				} else {
					_ = extendInterval(set, blk.Frames, blk.N, 25, h.Origin, h.StartFrame, &set.Anchors[0])
				}
			}
			usExt := float64(time.Since(st2).Microseconds()) / float64(iter)
			varRows = append(varRows, varRow{Block: blk.ID, Variant: v.Name, Anchors: len(set.Anchors),
				Samples: len(v.Tpl.Samples), Dense: len(v.Tpl.Dense), MSPerBlock: round3(ms),
				US_Extend: round3(usExt), Hit: h.Hit, Start: h.StartFrame, End: h.EndFrame})
		}
	}
	for _, r := range varRows {
		t.Logf("控制变量 %s %-28s anchors=%2d samples=%3d dense=%3d → 总 %6.1fms（延展 %6.1fµs）命中=%v [%d,%d)",
			r.Block, r.Variant, r.Anchors, r.Samples, r.Dense, r.MSPerBlock, r.US_Extend, r.Hit, r.Start, r.End)
	}

	bxWriteJSON(t, filepath.Join(s0DataDir(t), "extra_checks.json"), map[string]any{
		"short_block_rows": rows,
		"extend_rows":      extRows,
		"match_cost_rows":  costRows,
		"controlled_rows":  varRows,
		"storage":          storage,
		"note": "captain 复核后追加：PartialAnchor 在 100–150 帧正片块上的误判率 + 逐帧延展的误差/代价",
	})
}

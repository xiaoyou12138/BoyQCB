package core

// S0 质量地基：多锚点子模板 + 可对齐区间延展的参数实验与留出块矩阵评测。
//
// 真值来自 tools/s0truth（第三方 ffmpeg + 像素对角线 + 块内切点派生），
// 见 docs/range-clean/verify/s0/data/truth.json；本文件只读真值与已解码的 32x18 灰度帧，
// 不参与真值生成，避免「用被测代码自报的数字当真值」。
//
//	go run ./tools/s0truth                       # 先生成真值与帧缓存
//	go test ./internal/core -run TestS0MultiAnchor -v -timeout 3600s
//
// 产物：docs/range-clean/verify/s0/data/*.json

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"testing"
	"time"
)

// ---------------------------------------------------------------- 真值与帧

type s0Block struct {
	ID       string   `json:"id"`
	Source   string   `json:"source"`
	Label    string   `json:"label"`
	TS       string   `json:"ts"`
	Frames   int      `json:"frames"`
	FPS      float64  `json:"fps"`
	RawFile  string   `json:"raw_file"`
	Truth    [][2]int `json:"truth_spans"`
	TruthSrc string   `json:"truth_provenance"`
	Cuts     []int    `json:"cuts"`
	Align    *struct {
		TplFrames   int                `json:"tpl_frames"`
		LowCount    int                `json:"low_count"`
		OffsetMode  int                `json:"offset_mode"`
		BodyQuant   map[string]float64 `json:"body_score_quantiles"`
		BodyHeadMax float64            `json:"body_head_max_score"`
		BodyTailMax float64            `json:"body_tail_max_score"`
	} `json:"align,omitempty"`
}

type s0TruthFile struct {
	Note    string            `json:"note"`
	Caliber map[string]string `json:"caliber"`
	Blocks  []s0Block         `json:"blocks"`
}

func s0DataDir(t *testing.T) string {
	t.Helper()
	d := filepath.Join(bxRoot(t), "docs", "range-clean", "verify", "s0", "data")
	if err := os.MkdirAll(d, 0755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	return d
}

func s0LoadTruth(t *testing.T) *s0TruthFile {
	t.Helper()
	path := filepath.Join(s0DataDir(t), "truth.json")
	var tf s0TruthFile
	if err := jsonUnmarshalFile(path, &tf); err != nil {
		t.Fatalf("读真值 %s: %v（先跑 go run ./tools/s0truth）", path, err)
	}
	if len(tf.Blocks) == 0 {
		t.Fatalf("真值为空")
	}
	return &tf
}

func s0LoadFrames(t *testing.T, b s0Block) []byte {
	t.Helper()
	path := filepath.Join(bxRoot(t), filepath.FromSlash(b.RawFile))
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读帧 %s: %v", path, err)
	}
	if len(raw) != b.Frames*templateThumbW*templateThumbH {
		t.Fatalf("%s 帧字节异常: %d != %d*%d", b.ID, len(raw), b.Frames,
			templateThumbW*templateThumbH)
	}
	return raw
}

// s0Tpl 读一份模板 JSON。
func s0Tpl(t *testing.T, rel string) *AdTemplate {
	t.Helper()
	var tpl AdTemplate
	if err := jsonUnmarshalFile(filepath.Join(bxRoot(t), filepath.FromSlash(rel)), &tpl); err != nil {
		t.Fatalf("读模板 %s: %v", rel, err)
	}
	return &tpl
}

// ---------------------------------------------------------------- 指标

// s0PR 帧级 precision/recall（真值与预测都按帧集合算，无容差）。
func s0PR(truth, pred []bxSpan) (p, r float64, tp, fp, fn int) {
	return bxPRExact(truth, pred)
}

func s0Spans(v [][2]int) []bxSpan {
	out := make([]bxSpan, 0, len(v))
	for _, s := range v {
		out = append(out, bxSpan{Start: s[0], End: s[1]})
	}
	return out
}

// s0BoundaryErr 返回 [起点绝对误差, 终点绝对误差]（帧），未命中时返回 -1。
func s0BoundaryErr(truth [][2]int, hit bool, start, end int) (int, int) {
	if len(truth) == 0 || !hit {
		return -1, -1
	}
	bestS, bestE := math.MaxInt32, math.MaxInt32
	for _, tr := range truth {
		// 只与真实区间有交集的预测才算同一个广告位
		if end <= tr[0] || start >= tr[1] {
			continue
		}
		if v := absInt(start - tr[0]); v < bestS {
			bestS = v
		}
		if v := absInt(end - tr[1]); v < bestE {
			bestE = v
		}
	}
	if bestS == math.MaxInt32 {
		return -1, -1
	}
	return bestS, bestE
}

func s0Quantiles(v []float64) map[string]float64 {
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

// s0EvalBlock 在单个块上跑一次检测，返回结果行。
func s0EvalBlock(t *testing.T, b s0Block, tpl *AdTemplate, p MultiAnchorParams,
	set *MultiAnchorSet, frames []byte, dirty bool) map[string]any {
	t.Helper()
	start := time.Now()
	var hit MultiAnchorHit
	if set == nil {
		var err error
		set, err = BuildMultiAnchorSet(tpl, p)
		if err != nil {
			t.Fatalf("%s: 建锚点失败: %v", b.ID, err)
		}
	}
	if dirty {
		hit = DetectS7Control(tpl, set, frames, b.Frames, b.FPS)
	} else {
		hit = DetectMultiAnchor(set, frames, b.Frames, b.FPS)
	}
	ms := float64(time.Since(start).Microseconds()) / 1000
	pred := []bxSpan{}
	if hit.Hit {
		pred = []bxSpan{{Start: hit.StartFrame, End: hit.EndFrame}}
	}
	prec, rec, tp, fp, fn := s0PR(s0Spans(b.Truth), pred)
	beS, beE := s0BoundaryErr(b.Truth, hit.Hit, hit.StartFrame, hit.EndFrame)
	row := map[string]any{
		"block": b.ID, "source": b.Source, "label": b.Label, "frames": b.Frames, "fps": b.FPS,
		"truth": b.Truth, "hit": hit.Hit, "votes": hit.Votes, "score": hit.Score,
		"start": hit.StartFrame, "end": hit.EndFrame, "length": hit.Length,
		"origin": hit.Origin, "best_anchor": hit.BestAnchor,
		"precision": round3(prec), "recall": round3(rec), "tp": tp, "fp": fp, "fn": fn,
		"boundary_start_err": beS, "boundary_end_err": beE, "ms": round3(ms),
		"extend_matched": hit.Extend.Matched, "extend_samples": hit.Extend.Samples,
		"extend_lo": hit.Extend.LoFrame, "extend_hi": hit.Extend.HiFrame,
		"extend_lo_reason": hit.Extend.ReasonLo, "extend_hi_reason": hit.Extend.ReasonHi,
		"anchors": len(set.Anchors),
	}
	return row
}

// s0Aggregate 汇总一批结果行：帧级 micro P/R、块级命中、正片误判、边界误差、耗时。
func s0Aggregate(rows []map[string]any) map[string]any {
	tp, fp, fn := 0, 0, 0
	adBlocks, adHit, adHitWithin5, adHitWithin15 := 0, 0, 0, 0
	bodyBlocks, bodyFP := 0, 0
	bodyScores := []float64{}
	adScores := []float64{}
	beS, beE := []int{}, []int{}
	msList := []float64{}
	unmatchedBodies := []string{}
	for _, r := range rows {
		tp += r["tp"].(int)
		fp += r["fp"].(int)
		fn += r["fn"].(int)
		msList = append(msList, r["ms"].(float64))
		hit, _ := r["hit"].(bool)
		if r["label"].(string) == "ad" {
			adBlocks++
			if hit {
				adHit++
				bs, _ := r["boundary_start_err"].(int)
				if bs >= 0 && bs <= 5 && r["boundary_end_err"].(int) <= 5 {
					adHitWithin5++
				}
				if bs >= 0 && bs <= 15 && r["boundary_end_err"].(int) <= 15 {
					adHitWithin15++
				}
			}
			if bs, ok := r["boundary_start_err"].(int); ok && bs >= 0 {
				beS = append(beS, bs)
				beE = append(beE, r["boundary_end_err"].(int))
			}
			if sc, ok := r["score"].(float64); ok && sc >= 0 {
				adScores = append(adScores, sc)
			}
		} else {
			bodyBlocks++
			if hit {
				bodyFP++
				unmatchedBodies = append(unmatchedBodies, r["block"].(string))
			}
			bodyScores = append(bodyScores, r["score"].(float64))
		}
	}
	p, r := 0.0, 0.0
	if tp+fp > 0 {
		p = float64(tp) / float64(tp+fp)
	}
	if tp+fn > 0 {
		r = float64(tp) / float64(tp+fn)
	}
	out := map[string]any{
		"blocks": len(rows), "ad_blocks": adBlocks, "body_blocks": bodyBlocks,
		"ad_hit": adHit, "body_false_positive": bodyFP, "body_fp_blocks": unmatchedBodies,
		"ad_hit_within_5f": adHitWithin5, "ad_hit_within_15f": adHitWithin15,
		"frame_precision": round3(p), "frame_recall": round3(r), "tp": tp, "fp": fp, "fn": fn,
		"body_score_quantiles":         s0Quantiles(bodyScores),
		"ad_score_quantiles":           s0Quantiles(adScores),
		"boundary_start_err_quantiles": s0Quantiles(intsToFloats(beS)),
		"boundary_end_err_quantiles":   s0Quantiles(intsToFloats(beE)),
		"match_ms_quantiles":           s0Quantiles(msList),
	}
	return out
}

func intsToFloats(v []int) []float64 {
	out := make([]float64, len(v))
	for i, x := range v {
		out[i] = float64(x)
	}
	return out
}

// ---------------------------------------------------------------- 实验

func TestS0MultiAnchor(t *testing.T) {
	tf := s0LoadTruth(t)
	frames := map[string][]byte{}
	byID := map[string]s0Block{}
	for _, b := range tf.Blocks {
		byID[b.ID] = b
	}
	need := func(id string) s0Block {
		b, ok := byID[id]
		if !ok {
			t.Fatalf("真值缺块 %s", id)
		}
		if _, ok := frames[id]; !ok {
			frames[id] = s0LoadFrames(t, b)
		}
		return b
	}
	tplA := s0Tpl(t, "benchdata/s0/tpl/tplA.json")
	tplB := s0Tpl(t, "benchdata/s0/tpl/tplB.json")
	tplF := s0Tpl(t, "benchdata/s0/tpl/tplF.json")
	// 线上实际在用的模板（713 帧 / 28.52s，其中 217 帧是正片）
	tplShipped := s0Tpl(t, "docs/range-clean/bench/ledger/template_filmA.json")
	t.Logf("模板：A=%d帧/%.2fs B=%d帧/%.2fs F=%d帧/%.2fs shipped=%d帧/%.2fs",
		tplA.FrameCount, tplA.Duration, tplB.FrameCount, tplB.Duration,
		tplF.FrameCount, tplF.Duration, tplShipped.FrameCount, tplShipped.Duration)

	// 受控重剪样本：A 片同帧率（25fps）真帧裁切，覆盖「同素材 + 改 in/out + 换位置」。
	// 说明：真实语料里不存在这一类的广告位（A 两个广告位 in/out 完全相同，第三片只有 1 个广告位），
	// 所以按 r2 的做法用真帧构造，真值由构造决定。
	adClips := s0SliceFrames(need("A1"), frames["A1"], 194, 690) // 真广告 496 帧
	bodyA := s0SliceFrames(need("A2"), frames["A2"], 0, 400)     // 正片 25fps
	recuts := []s0Block{
		{ID: "R1_tailcut60", Source: "A", Label: "ad", Frames: 60 + 436, FPS: 25,
			Truth: [][2]int{{60, 60 + 436}}, TruthSrc: "构造：正片 60 帧 + 广告前 436 帧（尾截 60）"},
		{ID: "R2_tailcut120", Source: "A", Label: "ad", Frames: 60 + 376, FPS: 25,
			Truth: [][2]int{{60, 60 + 376}}, TruthSrc: "构造：正片 60 帧 + 广告前 376 帧（块比模板短）"},
		{ID: "R3_headcut60", Source: "A", Label: "ad", Frames: 436 + 60, FPS: 25,
			Truth: [][2]int{{0, 436}}, TruthSrc: "构造：广告后 436 帧（in 点后移 60）+ 正片 60 帧"},
		{ID: "R4_bothbody", Source: "A", Label: "ad", Frames: 120 + 496 + 60, FPS: 25,
			Truth: [][2]int{{120, 616}}, TruthSrc: "构造：正片 120 + 完整广告 496 + 正片 60"},
		{ID: "R5_inout", Source: "A", Label: "ad", Frames: 416 + 40, FPS: 25,
			Truth: [][2]int{{0, 416}}, TruthSrc: "构造：广告 [40,456) + 正片 40（in/out 同时改）"},
		{ID: "R6_4sclip", Source: "A", Label: "ad", Frames: 60 + 100, FPS: 25,
			Truth: [][2]int{{60, 160}}, TruthSrc: "构造：正片 60 + 广告 100 帧（4s，短于子模板）"},
	}
	for i := range recuts {
		switch recuts[i].ID {
		case "R1_tailcut60":
			frames[recuts[i].ID] = s0Join(s0Sub(bodyA, 0, 60), s0Sub(adClips, 0, 436))
		case "R2_tailcut120":
			frames[recuts[i].ID] = s0Join(s0Sub(bodyA, 0, 60), s0Sub(adClips, 0, 376))
		case "R3_headcut60":
			frames[recuts[i].ID] = s0Join(s0Sub(adClips, 60, 496), s0Sub(bodyA, 0, 60))
		case "R4_bothbody":
			frames[recuts[i].ID] = s0Join(s0Sub(bodyA, 0, 120), adClips, s0Sub(bodyA, 200, 260))
		case "R5_inout":
			frames[recuts[i].ID] = s0Join(s0Sub(adClips, 40, 456), s0Sub(bodyA, 0, 40))
		case "R6_4sclip":
			frames[recuts[i].ID] = s0Join(s0Sub(bodyA, 0, 60), s0Sub(adClips, 0, 100))
		}
	}
	// 评测矩阵：真值块 + 受控重剪块
	matrix := make([]s0Block, 0, len(tf.Blocks)+len(recuts))
	for _, b := range tf.Blocks {
		need(b.ID)
		matrix = append(matrix, b)
	}
	for _, b := range recuts {
		if len(frames[b.ID]) != b.Frames*templateThumbW*templateThumbH {
			t.Fatalf("%s 构造帧数不对: %d", b.ID, len(frames[b.ID])/(templateThumbW*templateThumbH))
		}
		matrix = append(matrix, b)
	}
	// 角色划分：模板学习源（in-sample）/ 真留出广告位 / 正片。
	// 只报「全体」会把 in-sample 的 0 分自匹配混进 P/R 里，看起来比真实水平好。
	roleOf := func(id string) string {
		switch id {
		case "A0", "B_ad", "F_ad":
			return "train_source" // 模板就是从这块学的，自匹配，P/R 必然≈1
		case "A1":
			return "holdout_ad_real" // 同素材、不同位置的真实广告位（唯一真实留出广告位）
		}
		if len(id) > 0 && id[0] == 'R' {
			return "holdout_ad_synth" // 受控重剪（真实语料里不存在这一类）
		}
		return "body"
	}
	roleRows := func(rows []map[string]any, role string) []map[string]any {
		out := []map[string]any{}
		for _, r := range rows {
			if roleOf(r["block"].(string)) == role {
				out = append(out, r)
			}
		}
		return out
	}
	tplOf := func(b s0Block) *AdTemplate {
		switch b.Source {
		case "A":
			return tplA
		case "B":
			return tplB
		default:
			return tplF
		}
	}

	// ===== 阶段 1：锚点间隔 × 子模板长度（命中阈值/延展阈值先用 8.0） =====
	type gridRow struct {
		SubSec    float64          `json:"sub_seconds"`
		StepSec   float64          `json:"anchor_step_seconds"`
		SubFrames map[string]int   `json:"sub_frames_by_fps"`
		Agg       map[string]any   `json:"aggregate"`
		PerBlock  []map[string]any `json:"per_block"`
	}
	gridRows := []gridRow{}
	for _, subSec := range []float64{3, 6, 10} {
		for _, stepSec := range []float64{1, 2, 4} {
			params := DefaultMultiAnchorParams()
			params.SubLenFrames = SubLenForFPS(subSec, 25) // 模板帧率 25/30 分别换算
			params.AnchorStepFrames = SubLenForFPS(stepSec, 25)
			params.HitThreshold, params.ExtendThreshold = templateMaxDiff, templateMaxDiff
			params.HitStrideFrames = 5
			rows := []map[string]any{}
			for _, b := range matrix {
				tpl := tplOf(b)
				set, err := BuildMultiAnchorSet(tpl, s0ParamsForFPS(params, tpl))
				if err != nil {
					t.Fatalf("%s: %v", b.ID, err)
				}
				rows = append(rows, s0EvalBlock(t, b, tpl, s0ParamsForFPS(params, tpl), set, frames[b.ID], false))
			}
			agg := s0Aggregate(rows)
			gridRows = append(gridRows, gridRow{SubSec: subSec, StepSec: stepSec,
				SubFrames: map[string]int{"25fps": SubLenForFPS(subSec, 25), "30fps": SubLenForFPS(subSec, 30)},
				Agg:       agg, PerBlock: rows})
			t.Logf("子模板 %.0fs(帧 25fps=%d) 间隔 %.0fs：帧级 P=%.3f R=%.3f 广告命中 %v/%v 正片误判 %v/%v 命中±5帧 %v 分数p0=%.2f 耗时p50=%.1fms",
				subSec, SubLenForFPS(subSec, 25), stepSec,
				agg["frame_precision"], agg["frame_recall"], agg["ad_hit"], agg["ad_blocks"],
				agg["body_false_positive"], agg["body_blocks"], agg["ad_hit_within_5f"],
				agg["body_score_quantiles"].(map[string]float64)["p0"],
				agg["match_ms_quantiles"].(map[string]float64)["p50"])
		}
	}
	bxWriteJSON(t, filepath.Join(s0DataDir(t), "params_grid.json"), map[string]any{"rows": gridRows})

	// ===== 阶段 2：阈值标定（固定子模板 6s / 间隔 2s，逐帧精扫） =====
	base := DefaultMultiAnchorParams()
	base.SubLenFrames = SubLenForFPS(6, 25)
	base.AnchorStepFrames = SubLenForFPS(2, 25)
	base.HitStrideFrames = DefaultMultiAnchorParams().HitStrideFrames // 与线上默认一致（粗扫 5 + 精修）
	thrRows := []map[string]any{}
	// 扫到「开始破坏」为止，才能说明 8.0 留了多少余量：上界由正片最低分（约 30）给出。
	for _, hitThr := range []float64{4, 6, 8, 10, 12, 16, 20, 24, 26, 28, 30, 32} {
		for _, extThr := range []float64{4, 6, 8, 10, 12, 20, 26, 30, 34} {
			if extThr != 8 && hitThr != 8 {
				continue // 先做两条一维扫描 + 对角交叉，避免 7×5 全网格拖长实验
			}
			params := base
			params.HitThreshold, params.ExtendThreshold = hitThr, extThr
			rows := []map[string]any{}
			for _, b := range matrix {
				tpl := tplOf(b)
				pf := s0ParamsForFPS(params, tpl)
				set, err := BuildMultiAnchorSet(tpl, pf)
				if err != nil {
					t.Fatalf("%s: %v", b.ID, err)
				}
				rows = append(rows, s0EvalBlock(t, b, tpl, pf, set, frames[b.ID], false))
			}
			agg := s0Aggregate(rows)
			thrRows = append(thrRows, map[string]any{"hit_thr": hitThr, "extend_thr": extThr,
				"aggregate": agg})
			t.Logf("阈值 hit=%.0f ext=%.0f：P=%.3f R=%.3f 广告命中 %v/%v 正片误判 %v 边界误差 p95 起=%v 止=%v",
				hitThr, extThr, agg["frame_precision"], agg["frame_recall"],
				agg["ad_hit"], agg["ad_blocks"], agg["body_false_positive"],
				agg["boundary_start_err_quantiles"].(map[string]float64)["p95"],
				agg["boundary_end_err_quantiles"].(map[string]float64)["p95"])
		}
	}
	bxWriteJSON(t, filepath.Join(s0DataDir(t), "threshold_sweep.json"), map[string]any{"rows": thrRows})

	// ===== 阶段 3：选定参数下的逐块明细 + 成本（stride=1 与 5 对比） =====
	final := s0ParamsForFPS(base, tplA)
	finalJSON := map[string]any{"params": final}
	finalRows := []map[string]any{}
	for _, b := range matrix {
		tpl := tplOf(b)
		pf := s0ParamsForFPS(base, tpl)
		set, err := BuildMultiAnchorSet(tpl, pf)
		if err != nil {
			t.Fatalf("%s: %v", b.ID, err)
		}
		finalRows = append(finalRows, s0EvalBlock(t, b, tpl, pf, set, frames[b.ID], false))
	}
	finalJSON["per_block"] = finalRows
	aggAll := s0Aggregate(finalRows)
	finalJSON["aggregate"] = aggAll
	finalJSON["aggregate_by_role"] = map[string]any{
		"train_source":     s0Aggregate(roleRows(finalRows, "train_source")),
		"holdout_ad_real":  s0Aggregate(roleRows(finalRows, "holdout_ad_real")),
		"holdout_ad_synth": s0Aggregate(roleRows(finalRows, "holdout_ad_synth")),
		"body":             s0Aggregate(roleRows(finalRows, "body")),
	}
	bxWriteJSON(t, filepath.Join(s0DataDir(t), "holdout_eval.json"), finalJSON)
	aggFinal := aggAll
	t.Logf("选定参数（全体）：帧级 P=%.4f R=%.4f | 广告命中 %v/%v（±5帧 %v，±15帧 %v）| 正片误判 %v/%v",
		aggFinal["frame_precision"], aggFinal["frame_recall"], aggFinal["ad_hit"], aggFinal["ad_blocks"],
		aggFinal["ad_hit_within_5f"], aggFinal["ad_hit_within_15f"],
		aggFinal["body_false_positive"], aggFinal["body_blocks"])
	for _, role := range []string{"train_source", "holdout_ad_real", "holdout_ad_synth", "body"} {
		a := s0Aggregate(roleRows(finalRows, role))
		if a["blocks"].(int) == 0 {
			continue
		}
		t.Logf("  角色 %-17s 块=%v P=%.4f R=%.4f 命中 %v/%v 误判 %v | 正片分数 %v",
			role, a["blocks"], a["frame_precision"], a["frame_recall"], a["ad_hit"], a["ad_blocks"],
			a["body_false_positive"], a["body_score_quantiles"])
	}

	// 粗扫 vs 精扫的耗时-精度折中
	strideRows := []map[string]any{}
	for _, stride := range []int{1, 3, 5} {
		p := base
		p.HitStrideFrames = stride
		rows := []map[string]any{}
		for _, b := range matrix {
			tpl := tplOf(b)
			pf := s0ParamsForFPS(p, tpl)
			set, _ := BuildMultiAnchorSet(tpl, pf)
			rows = append(rows, s0EvalBlock(t, b, tpl, pf, set, frames[b.ID], false))
		}
		a := s0Aggregate(rows)
		strideRows = append(strideRows, map[string]any{"stride": stride, "aggregate": a})
		t.Logf("扫描步长 %d：P=%.3f R=%.3f 命中 %v/%v 耗时 p50=%.1fms p95=%.1fms",
			stride, a["frame_precision"], a["frame_recall"], a["ad_hit"], a["ad_blocks"],
			a["match_ms_quantiles"].(map[string]float64)["p50"], a["match_ms_quantiles"].(map[string]float64)["p95"])
	}
	bxWriteJSON(t, filepath.Join(s0DataDir(t), "stride_cost.json"), map[string]any{"rows": strideRows})

	// ===== 阶段 3b：区间终点策略（末尾补 0/2/4 帧）的边界误差 / 误删正片权衡 =====
	edgeRows := []map[string]any{}
	for _, pad := range []int{0, 2, 4} {
		p := base
		p.EndPadFrames = pad
		p.HitStrideFrames = 5
		rows := []map[string]any{}
		for _, b := range matrix {
			tpl := tplOf(b)
			pf := s0ParamsForFPS(p, tpl)
			set, _ := BuildMultiAnchorSet(tpl, pf)
			rows = append(rows, s0EvalBlock(t, b, tpl, pf, set, frames[b.ID], false))
		}
		a := s0Aggregate(rows)
		bodyCutFrames := 0
		for _, r := range rows {
			if r["label"].(string) != "ad" || !r["hit"].(bool) {
				continue
			}
			bodyCutFrames += r["fp"].(int)
		}
		edgeRows = append(edgeRows, map[string]any{"end_pad_frames": pad, "aggregate": a,
			"body_frames_cut": bodyCutFrames})
		t.Logf("终点补 %d 帧：P=%.4f R=%.4f 误删正片 %d 帧 | 终点误差 p50=%v p95=%v p100=%v",
			pad, a["frame_precision"], a["frame_recall"], bodyCutFrames,
			a["boundary_end_err_quantiles"].(map[string]float64)["p50"],
			a["boundary_end_err_quantiles"].(map[string]float64)["p95"],
			a["boundary_end_err_quantiles"].(map[string]float64)["p100"])
	}
	bxWriteJSON(t, filepath.Join(s0DataDir(t), "edge_policy.json"), map[string]any{"rows": edgeRows})

	// ===== 阶段 4：短块策略（第三片 50/56 帧正片块 + 4s 广告块） =====
	shortIDs := []string{"F_b32", "F_b125", "F_b214", "F_b632", "R6_4sclip"}
	shortRows := []map[string]any{}
	for _, partial := range []bool{false, true} {
		for _, adaptive := range []bool{false, true} {
			p := base
			p.PartialAnchor = partial
			p.AdaptiveShort = adaptive
			p.MinBlockFrames = 50
			rows := []map[string]any{}
			for _, id := range shortIDs {
				b, ok := byID[id]
				if !ok {
					for _, rb := range recuts {
						if rb.ID == id {
							b = rb
						}
					}
				}
				tpl := tplOf(b)
				pf := s0ParamsForFPS(p, tpl)
				// 短块策略：块比子模板跨度还短时，把子模板缩到块长（仍要求 MinSamples 个样本）
				if adaptive {
					if span := int(math.Round(float64(pf.SubLenFrames) / tpl.FPS * b.FPS)); span > b.Frames {
						pf.SubLenFrames = int(math.Round(float64(b.Frames) / b.FPS * tpl.FPS))
						if pf.SubLenFrames < pf.MinSamples*templateSampleStep {
							pf.SubLenFrames = pf.MinSamples * templateSampleStep
						}
					}
				}
				set, err := BuildMultiAnchorSet(tpl, pf)
				if err != nil {
					rows = append(rows, map[string]any{"block": id, "err": err.Error()})
					continue
				}
				rows = append(rows, s0EvalBlock(t, b, tpl, pf, set, frames[id], false))
			}
			shortRows = append(shortRows, map[string]any{"partial_anchor": partial, "adaptive": adaptive,
				"min_block_frames": p.MinBlockFrames, "rows": rows})
			hitN, fpN := 0, 0
			for _, r := range rows {
				h, _ := r["hit"].(bool)
				lab, _ := r["label"].(string)
				if h && lab == "ad" {
					hitN++
				}
				if h && lab == "body" {
					fpN++
				}
			}
			t.Logf("短块 partial=%v adaptive=%v：广告命中 %d/1，正片误判 %d/%d",
				partial, adaptive, hitN, fpN, len(rows)-1)
		}
	}
	bxWriteJSON(t, filepath.Join(s0DataDir(t), "short_blocks.json"), map[string]any{"rows": shortRows})

	// ===== 阶段 5：改前基线 / 报告修法 C / 干净方案 三方对照 =====
	// 改前（S0 现状）在段级语义下的后果：
	//   - 整段模板（713 帧）对 block1(704 帧)：adLen > frameCount → 静默漏判 → 残留 100% 广告
	//   - 对 block0(713 帧)：命中 start=0 → 整块 drop → 多删正片 [0,144)+[640,713)
	// 这里用 S0（dirty）与干净方案在块内直接给出帧级区间，再把区间折算成段级动作。
	cmpRows := []map[string]any{}
	type cmpCase struct {
		ID   string
		Tpl  *AdTemplate
		Note string
	}
	for _, c := range []cmpCase{
		{"A0", tplShipped, "线上模板（713 帧，30.4% 正片污染）"},
		{"A1", tplShipped, "线上模板（713 帧，30.4% 正片污染）"},
		{"A0", tplA, "干净模板（A0[144,640) 496 帧）"},
		{"A1", tplA, "干净模板（A0[144,640) 496 帧）"},
	} {
		b := byID[c.ID]
		for _, mode := range []string{"s0_whole_template", "s7_multi_anchor_duration", "clean_multianchor"} {
			params := s0ParamsForFPS(base, c.Tpl)
			set, err := BuildMultiAnchorSet(c.Tpl, params)
			if err != nil {
				t.Fatalf("%s: %v", c.ID, err)
			}
			adLenFromTpl := int(math.Round(c.Tpl.Duration * b.FPS))
			row := map[string]any{"block": c.ID, "template": c.Tpl.ID, "template_frames": c.Tpl.FrameCount,
				"template_seconds": c.Tpl.Duration, "note": c.Note, "mode": mode,
				"adlen_from_template": adLenFromTpl, "block_frames": b.Frames}
			switch mode {
			case "s0_whole_template":
				// 线上整段模板：命中后区间 = [start, start+adLen)
				if adLenFromTpl > b.Frames {
					row["hit"] = false
					row["start"], row["end"] = -1, -1
					row["reason"] = "adLen>frameCount → 静默漏判"
				} else {
					st, sc, ok := MatchAdTemplate(c.Tpl, frames[b.ID], b.Frames, b.FPS)
					row["hit"] = ok
					row["score"] = r3(sc)
					if ok {
						row["start"], row["end"] = st, st+adLenFromTpl
					}
				}
			case "s7_multi_anchor_duration":
				h := DetectS7Control(c.Tpl, set, frames[b.ID], b.Frames, b.FPS)
				row["hit"] = h.Hit
				row["score"] = h.Score
				row["start"], row["end"] = h.StartFrame, h.EndFrame
				row["votes"] = h.Votes
			case "clean_multianchor":
				h := DetectMultiAnchor(set, frames[b.ID], b.Frames, b.FPS)
				row["hit"] = h.Hit
				row["score"] = h.Score
				row["start"], row["end"] = h.StartFrame, h.EndFrame
				row["votes"] = h.Votes
				row["origin"] = h.Origin
				row["extend_matched"] = h.Extend.Matched
			}
			// 帧级后果：残留广告 / 误删正片
			start, _ := row["start"].(int)
			end, _ := row["end"].(int)
			hit, _ := row["hit"].(bool)
			adSet := map[int]bool{}
			for _, tr := range b.Truth {
				for i := tr[0]; i < tr[1]; i++ {
					adSet[i] = true
				}
			}
			adRemain, bodyCut := len(adSet), 0 // 未命中 = 广告全留、正片不删
			if hit && start >= 0 && end > start {
				adRemain = 0
				for i := range adSet {
					if i < start || i >= end {
						adRemain++
					}
				}
				for i := start; i < end && i < b.Frames; i++ {
					if !adSet[i] {
						bodyCut++
					}
				}
			}
			row["ad_frames_remaining"] = adRemain
			row["ad_seconds_remaining"] = round3(float64(adRemain) / b.FPS)
			row["body_frames_cut"] = bodyCut
			row["body_seconds_cut"] = round3(float64(bodyCut) / b.FPS)
			cmpRows = append(cmpRows, row)
			t.Logf("%s %-26s tpl=%-14s 命中=%v [%v,%v) 残留广告 %.2fs 误删正片 %.2fs",
				c.ID, mode, c.Tpl.ID, row["hit"], row["start"], row["end"],
				row["ad_seconds_remaining"], row["body_seconds_cut"])
		}
	}
	bxWriteJSON(t, filepath.Join(s0DataDir(t), "baseline_compare.json"), map[string]any{"rows": cmpRows})

	// ===== 阶段 6：正片块分数分布（完整分位，含受控重剪/短块） =====
	bodyRows := []map[string]any{}
	for _, r := range finalRows {
		if r["label"].(string) == "body" {
			bodyRows = append(bodyRows, r)
		}
	}
	bxWriteJSON(t, filepath.Join(s0DataDir(t), "body_scores.json"), map[string]any{
		"rows": bodyRows, "quantiles": s0Aggregate(finalRows)["body_score_quantiles"],
		"note": "分数=命中锚点的最小平均灰度差（0..255）；阈值 8.0。分位越高说明正片离阈值越远。",
	})
	t.Logf("正片块 %d 个：分数 %v", len(bodyRows),
		s0Aggregate(finalRows)["body_score_quantiles"])
}

// s0ParamsForFPS 把「按 25fps 表达的帧数参数」换算到模板帧率（同一份模板只会用一种帧率）。
// 之所以这么做：模板的帧率决定子模板的帧数，而块帧率决定跨度（blockSpan 里再换算）。
func s0ParamsForFPS(p MultiAnchorParams, tpl *AdTemplate) MultiAnchorParams {
	if tpl == nil || tpl.FPS <= 0 || math.Abs(tpl.FPS-25) < 0.01 {
		return p
	}
	scale := tpl.FPS / 25.0
	p.SubLenFrames = int(math.Round(float64(p.SubLenFrames) * scale))
	p.AnchorStepFrames = int(math.Round(float64(p.AnchorStepFrames) * scale))
	return p
}

func s0SliceFrames(b s0Block, frames []byte, lo, hi int) []byte {
	n := templateThumbW * templateThumbH
	if lo < 0 || hi > b.Frames || hi <= lo {
		panic(fmt.Sprintf("%s 越界 [%d,%d) / %d", b.ID, lo, hi, b.Frames))
	}
	return append([]byte(nil), frames[lo*n:hi*n]...)
}

// s0Sub 按**帧**裁切一段已解码的灰度帧（不是按字节）。
func s0Sub(frames []byte, lo, hi int) []byte {
	n := templateThumbW * templateThumbH
	total := len(frames) / n
	if lo < 0 || hi > total || hi <= lo {
		panic(fmt.Sprintf("按帧裁切越界 [%d,%d) / %d", lo, hi, total))
	}
	return append([]byte(nil), frames[lo*n:hi*n]...)
}

func s0Join(parts ...[]byte) []byte {
	n := 0
	for _, p := range parts {
		n += len(p)
	}
	out := make([]byte, 0, n)
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}

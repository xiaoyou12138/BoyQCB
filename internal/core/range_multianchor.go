package core

// 段内广告检测：多锚点子模板（命中）+ 可对齐区间延展（定边界）。
//
// 为什么不是「多锚点 + 模板 Duration 当广告长度」：
//   docs/range-clean/verify/r2/report-r2.md §5 与 docs/range-clean/verify/captain/ad-interval.json
//   用逐帧像素对角线证明：A 片模板（713 帧 / 28.52s）里真正是广告的只有 [144,640) 共 496 帧，
//   另外 217 帧（30.4%）是正片。把 Duration 当广告长度会让第二个广告位（真值 [194,690)）
//   从 500 起删 713 帧 → 仍残留 12.24s 广告，还误删 0.56s 正片。
//
// 本文件的做法：
//   1) 命中：把模板切成若干「子模板（锚点）」，各自在候选块里滑窗找最小平均灰度差；至少
//      MinVotes 个锚点低于 HitThreshold 才算命中，并用「命中锚点 → 模板帧 0」的偏移中位数
//      得到对齐原点 O（抗噪，避免单个锚点跑偏）。
//   2) 定边界：以 O 为对齐原点，沿模板的采样网格逐样本比对候选块；连续可对齐的样本段
//      就是广告区间。区间长度由实测决定，**不再用 tpl.Duration**。这样模板里的正片部分
//      天然延展不过去（被自动剔除），也不会因为 adLen > frameCount 就放弃整块。
//
// 边界精度受模板采样步长限制（线上 templateSampleStep=5 帧 → 25fps 下 ±4 帧 = 0.16s，
// 30fps 下 ±5 帧 = 0.17s）；这是 S0 实测的边界帧误差来源，报告里按块给出。

import (
	"fmt"
	"math"
	"sort"
)

// MultiAnchorParams 是多锚点检测的全部可调参数。帧数一律用**帧**而不是秒：
// 同一份「6s 子模板」在 25fps 与 30fps 片源上是 150 / 180 帧，用秒会悄悄变成 5s / 6s。
type MultiAnchorParams struct {
	SubLenFrames     int     // 子模板长度（模板帧率下的帧数）
	AnchorStepFrames int     // 锚点间隔（模板帧率下的帧数）
	HitThreshold     float64 // 命中阈值：子模板平均灰度绝对差上限
	ExtendThreshold  float64 // 延展阈值：逐样本平均灰度绝对差上限
	MinVotes         int     // 至少多少个锚点命中才认
	MinSamples       int     // 单个锚点最少样本数（太少没有区分力）
	MinBlockFrames   int     // 候选块少于该帧数直接判无广告
	HitStrideFrames  int     // 命中粗扫步长（1 = 逐帧）
	AdaptiveShort    bool    // 块太短时允许把子模板缩到块长
	PartialAnchor    bool    // 样本落到块外时按可用样本打分（否则整锚点作废）
	MinPartialCover  float64 // PartialAnchor 下最少可用样本比例（0..1）
	MaxExtendGap     int     // 延展时允许连续失配的样本数（0 = 不允许断点）
	EndPadFrames     int     // 区间终点额外补的帧数（0 = 只取到最后一个命中样本的下一帧）
	PerFrameExtend   bool    // 延展按「逐帧」比对（需要模板带 Dense 密帧）；false 或模板无密帧时退回采样网格
}

// DefaultMultiAnchorParams 是 S0 参数实验的选定值，理由见
// docs/range-clean/verify/s0/report-s0.md §5。
func DefaultMultiAnchorParams() MultiAnchorParams {
	return MultiAnchorParams{
		SubLenFrames:     150, // 6s@25fps / 5s@30fps 的分界值，按片源帧率换算，见 SubLenForFPS
		AnchorStepFrames: 50,  // 2s
		HitThreshold:     templateMaxDiff,
		ExtendThreshold:  templateMaxDiff,
		MinVotes:         1,
		MinSamples:       6,
		MinBlockFrames:   50,
		// 粗扫 5 帧 + ±4 邻域精修：MAD 谷很窄，实测与逐帧扫描给出完全相同的 P/R 与边界，
		// 但成本只有 1/3（p50 23.0ms vs 77.1ms，见 verify/s0/report-s0.md §4.3）。
		HitStrideFrames:  5,
		AdaptiveShort:    true,
		PartialAnchor:    true,
		MinPartialCover:  0.5,
		MaxExtendGap:     0,
		EndPadFrames:     0,
		PerFrameExtend:   true,
	}
}

// rangeMultiAnchorParams 是段内检测实际使用的参数（S7 想调就改这里，不用碰 detectRangeAds）。
var rangeMultiAnchorParams = DefaultMultiAnchorParams()

// SubLenForFPS 把「秒」换算成帧（四舍五入到整数帧），避免跨帧率悄悄改语义。
func SubLenForFPS(seconds, fps float64) int {
	if fps <= 0 {
		return 0
	}
	return int(math.Round(seconds * fps))
}

// MultiAnchor 是一个锚点子模板：模板帧 [OffsetFrames, OffsetFrames+LenFrames) 的采样。
type MultiAnchor struct {
	Index        int
	OffsetFrames int
	LenFrames    int
	Duration     float64 // LenFrames / tplFPS
	Samples      []TemplateSample
}

// MultiAnchorSet 是一份模板切出来的锚点集合。
type MultiAnchorSet struct {
	TplID          string
	FPS            float64 // 模板帧率
	Width          int
	Height         int
	TemplateFrames int
	Anchors        []MultiAnchor
	Samples        []TemplateSample // 整份模板的采样点（延展阶段按这套网格对齐）
	Dense          []TemplateSample // 逐帧密帧（只用于延展；为空时退回采样网格）
	Params         MultiAnchorParams
}

// BuildMultiAnchorSet 按参数把模板切成锚点。模板太短时自动缩到模板长度（不报错，
// 因为「短模板」本身就是要被检测的输入之一）。
func BuildMultiAnchorSet(tpl *AdTemplate, p MultiAnchorParams) (*MultiAnchorSet, error) {
	if tpl == nil || len(tpl.Samples) == 0 || tpl.FPS <= 0 {
		return nil, fmt.Errorf("模板为空或缺少帧率")
	}
	w, h := tpl.Width, tpl.Height
	if w <= 0 || h <= 0 {
		w, h = templateThumbW, templateThumbH
	}
	tplFrames := tpl.FrameCount
	if tplFrames <= 0 {
		tplFrames = int(math.Round(tpl.Duration * tpl.FPS))
	}
	if tplFrames <= 0 {
		return nil, fmt.Errorf("模板没有有效帧数")
	}
	step := p.AnchorStepFrames
	if step <= 0 {
		step = tplFrames
	}
	sub := p.SubLenFrames
	if sub <= 0 || sub > tplFrames {
		sub = tplFrames
	}
	set := &MultiAnchorSet{TplID: tpl.ID, FPS: tpl.FPS, Width: w, Height: h,
		TemplateFrames: tplFrames, Params: p}
	set.Samples = append(set.Samples, tpl.Samples...)
	set.Dense = append(set.Dense, tpl.Dense...)
	idx := 0
	for off := 0; off < tplFrames; off += step {
		length := sub
		if off+length > tplFrames {
			length = tplFrames - off
		}
		samples := make([]TemplateSample, 0, length)
		for _, sm := range tpl.Samples {
			fi := int(math.Round(sm.Time * tpl.FPS))
			if fi >= off && fi < off+length {
				samples = append(samples, TemplateSample{Time: float64(fi-off) / tpl.FPS, Thumb: sm.Thumb})
			}
		}
		if len(samples) < p.MinSamples {
			continue
		}
		set.Anchors = append(set.Anchors, MultiAnchor{Index: idx, OffsetFrames: off, LenFrames: length,
			Duration: float64(length) / tpl.FPS, Samples: samples})
		idx++
	}
	if len(set.Anchors) == 0 {
		return nil, fmt.Errorf("模板样本太少，切不出锚点（samples=%d）", len(tpl.Samples))
	}
	return set, nil
}

// AnchorScore 一对锚点的检索结果。
type AnchorScore struct {
	Index      int     `json:"index"`
	Offset     int     `json:"offset_frames"`
	StartFrame int     `json:"best_start"` // 该锚点在候选块里的最佳起点
	Score      float64 `json:"best_score"`
	Hit        bool    `json:"hit"`
	Valid      bool    `json:"valid"` // 锚点长度能放进候选块
}

// MultiAnchorHit 是一次多锚点检测的完整结果。
type MultiAnchorHit struct {
	Hit        bool          `json:"hit"`
	TplID      string        `json:"tpl_id"`
	StartFrame int           `json:"start_frame"` // 实测广告区间（块内帧号）
	EndFrame   int           `json:"end_frame"`   // 不含
	Length     int           `json:"length_frames"`
	Score      float64       `json:"score"` // 命中锚点里的最小分
	Votes      int           `json:"votes"`
	BestAnchor int           `json:"best_anchor"`
	Origin     int           `json:"origin"` // 对齐原点：模板帧 0 对应的块帧
	Anchors    []AnchorScore `json:"anchors,omitempty"`
	Extend     ExtendInfo    `json:"extend"`
}

// ExtendInfo 记录延展阶段的证据，便于事后审计边界为什么停在这里。
type ExtendInfo struct {
	Samples    int     `json:"samples"`  // 落在模板采样网格上的样本数
	Matched    int     `json:"matched"`  // 阈值内的样本数
	LoFrame    int     `json:"lo_frame"` // 命中段的第一个样本帧
	HiFrame    int     `json:"hi_frame"` // 命中段最后一个样本帧（含）
	LoScore    float64 `json:"lo_score"` // 边界处（外一帧）的分数，用于解释停止
	HiScore    float64 `json:"hi_score"`
	SampleSpan int     `json:"sample_span"` // 采样步长（块帧）
	ReasonLo   string  `json:"reason_lo,omitempty"`
	ReasonHi   string  `json:"reason_hi,omitempty"`
	// EdgeHiTemplate 表示延展在模板末端停住（没有更多样本可比）。
	// 这种情况下块里的广告通常还有 ≤1 个采样步长的尾巴，按步长补齐比按 1 帧截断更接近真值。
	EdgeHiTemplate bool `json:"edge_hi_template,omitempty"`
}

// minAnchorFrames 把子模板长度换算到候选块帧率上的跨度（跨帧率复用模板用）。
func (a *MultiAnchor) blockSpan(blockFPS float64) int {
	if blockFPS <= 0 {
		return 0
	}
	span := int(math.Round(a.Duration * blockFPS))
	if span < 1 {
		span = 1
	}
	return span
}

// anchorScore 在候选块里为单个锚点找最佳起点（粗扫 + 邻域细化）。
// partial=true 时，落在块外的样本会被跳过（用于「块比自己子模板还短」与「广告短于子模板」两种情况），
// 要求可用样本比例不低于 minCover，避免只靠一两帧凑出来的假匹配。
func anchorScore(a *MultiAnchor, frames []byte, frameCount, w, h int, blockFPS float64,
	stride int, partial bool, minCover float64) (int, float64, bool) {
	n := w * h
	span := a.blockSpan(blockFPS)
	if !partial && span > frameCount {
		return -1, math.MaxFloat64, false
	}
	if len(frames) != frameCount*n {
		return -1, math.MaxFloat64, false
	}
	// 采样点换算：模板时间 -> 块帧偏移
	offs := make([]int, len(a.Samples))
	for i, sm := range a.Samples {
		offs[i] = int(math.Round(sm.Time * blockFPS))
	}
	scoreAt := func(start int) float64 {
		sum, used := 0, 0
		for i, sm := range a.Samples {
			if len(sm.Thumb) != n {
				return math.MaxFloat64
			}
			ci := start + offs[i]
			if ci < 0 || ci >= frameCount {
				if partial {
					continue
				}
				return math.MaxFloat64
			}
			used++
			off := ci * n
			for k := 0; k < n; k++ {
				d := int(frames[off+k]) - int(sm.Thumb[k])
				if d < 0 {
					d = -d
				}
				sum += d
			}
		}
		if used == 0 {
			return math.MaxFloat64
		}
		if minCover > 0 && float64(used)/float64(len(a.Samples)) < minCover {
			return math.MaxFloat64
		}
		return float64(sum) / float64(used*n)
	}
	maxStart := frameCount - span
	if partial {
		maxStart = frameCount - 1
	}
	if stride <= 1 {
		bestStart, best := -1, math.MaxFloat64
		for s := 0; s <= maxStart; s++ {
			if v := scoreAt(s); v < best {
				best, bestStart = v, s
			}
		}
		return bestStart, best, bestStart >= 0
	}
	// 粗扫：步长 stride；再在 ±(stride-1) 邻域逐帧细化（MAD 谷极窄，够用）。
	coarseStart, coarse := -1, math.MaxFloat64
	for s := 0; s <= maxStart; s += stride {
		if v := scoreAt(s); v < coarse {
			coarse, coarseStart = v, s
		}
	}
	if coarseStart < 0 {
		return -1, math.MaxFloat64, false
	}
	bestStart, best := coarseStart, coarse
	lo := coarseStart - (stride - 1)
	hi := coarseStart + (stride - 1)
	for s := lo; s <= hi; s++ {
		if s < 0 || s > maxStart {
			continue
		}
		if v := scoreAt(s); v < best {
			best, bestStart = v, s
		}
	}
	return bestStart, best, true
}

// DetectMultiAnchor 在候选块的连续灰度帧里检测模板广告区间。
// frames 为 frameCount 个 w*h 灰度缩略帧（与 extractVideoFramesFile 输出一致）。
func DetectMultiAnchor(set *MultiAnchorSet, frames []byte, frameCount int, blockFPS float64) MultiAnchorHit {
	out := MultiAnchorHit{TplID: set.TplID, StartFrame: -1, EndFrame: -1, Score: math.MaxFloat64}
	if set == nil || len(set.Anchors) == 0 || blockFPS <= 0 || frameCount <= 0 {
		return out
	}
	if frameCount < set.Params.MinBlockFrames {
		out.Extend.ReasonLo = fmt.Sprintf("block_frames(%d)<min(%d)", frameCount, set.Params.MinBlockFrames)
		return out
	}
	stride := set.Params.HitStrideFrames
	if stride < 1 {
		stride = 1
	}
	out.Anchors = make([]AnchorScore, 0, len(set.Anchors))
	bestIdx, bestStart, bestScore := -1, -1, math.MaxFloat64
	minAllIdx, minAllStart, minAll := -1, -1, math.MaxFloat64
	votes := 0
	for i := range set.Anchors {
		a := &set.Anchors[i]
		st, sc, ok := anchorScore(a, frames, frameCount, set.Width, set.Height, blockFPS, stride,
			set.Params.PartialAnchor, set.Params.MinPartialCover)
		hit := ok && sc <= set.Params.HitThreshold
		out.Anchors = append(out.Anchors, AnchorScore{Index: a.Index, Offset: a.OffsetFrames,
			StartFrame: st, Score: scoreOrZero(sc), Hit: hit, Valid: ok})
		if ok && sc < minAll {
			minAll, minAllStart, minAllIdx = sc, st, a.Index
		}
		if hit {
			votes++
			if sc < bestScore {
				bestScore, bestStart, bestIdx = sc, st, a.Index
			}
		}
	}
	out.Votes = votes
	// Score 始终报告「所有锚点里的最小分」，与是否命中无关：
	// 正片块的假阳性分数分布必须能被审计，而不是被一个 -1 哨兵吞掉。
	if votes > 0 && bestIdx >= 0 {
		out.Score = scoreOrZero(bestScore)
	} else {
		out.Score = scoreOrZero(minAll)
		_ = minAllStart
		_ = minAllIdx
	}
	if votes < maxInt(set.Params.MinVotes, 1) || bestIdx < 0 {
		return out
	}
	out.BestAnchor = bestIdx
	anchor := &set.Anchors[bestIdx]

	// 对齐原点：模板帧 0 落在候选块的哪一帧。取命中锚点的偏移中位数，抗单点跑偏。
	origins := make([]int, 0, votes)
	for _, as := range out.Anchors {
		if !as.Hit {
			continue
		}
		a := anchorByIndex(set, as.Index)
		if a == nil {
			continue
		}
		origins = append(origins, as.StartFrame-int(math.Round(float64(a.OffsetFrames)/set.FPS*blockFPS)))
	}
	origin := medianInt(origins)
	out.Origin = origin

	// 延展：把模板的特征点映射到候选块，连续命中段即广告区间。
	// 有密帧时逐帧比对（边界到 1 帧），否则退回采样网格（终点最多 -4 帧）。
	if set.Params.PerFrameExtend && len(set.Dense) > 0 {
		out.Extend = extendIntervalDense(set, frames, frameCount, blockFPS, origin, anchor.OffsetFrames)
	} else {
		out.Extend = extendInterval(set, frames, frameCount, blockFPS, origin, bestStart, anchor)
	}
	if out.Extend.Matched == 0 {
		return out
	}
	// 命中段允许保留 MaxExtendGap 个样本的空洞（抗一次压缩抖动），区间取空洞两侧的极大跨度。
	lo, hi := out.Extend.LoFrame, out.Extend.HiFrame
	start := clampInt(lo, 0, frameCount)
	end := hi + 1 + maxInt(set.Params.EndPadFrames, 0)
	// 终点一律取「最后一个命中样本的下一帧」，不做按步长补齐：
	// 补齐会稳定多删 4 帧（0.16s）正片，而少删的只是 ≤步长-1 帧的广告尾巴（≤0.17s）；
	// 误删正片是可见的画面跳变，留半帧广告不是。对比数据见 s0/data/edge_policy.json。
	end = clampInt(end, 0, frameCount)
	if end-start < set.Params.MinBlockFrames/2 {
		out.Extend.ReasonHi = fmt.Sprintf("interval_too_short(%d)", end-start)
		return out
	}
	out.Hit = true
	out.StartFrame, out.EndFrame = start, end
	out.Length = end - start
	return out
}

// extendInterval 以 origin 为对齐原点，沿模板采样网格逐样本比对，返回连续命中段。
// 起始连续性从 seedStart 所在样本开始向两侧走（不是全模板扫一遍取最大跨度），
// 这样命中锚点之外的、无关但偶尔相似的正片片段不会被吞进广告区间。
func extendInterval(set *MultiAnchorSet, frames []byte, frameCount int, blockFPS float64,
	origin, seedStart int, seed *MultiAnchor) ExtendInfo {
	info := ExtendInfo{LoFrame: -1, HiFrame: -1,
		SampleSpan: int(math.Round(float64(templateSampleStep) / set.FPS * blockFPS))}
	if info.SampleSpan < 1 {
		info.SampleSpan = 1
	}
	_ = seed
	n := set.Width * set.Height
	type pt struct {
		frame int
		score float64
	}
	pts := make([]pt, 0, len(set.Samples))
	for _, sm := range set.Samples {
		f := origin + int(math.Round(sm.Time*blockFPS))
		if f < 0 || f >= frameCount || len(sm.Thumb) != n {
			continue
		}
		s := frameMAD(frames, f, sm.Thumb, n)
		pts = append(pts, pt{frame: f, score: s})
	}
	info.Samples = len(pts)
	if len(pts) == 0 {
		return info
	}
	// 只用命中锚点覆盖的那一段样本做延展起点；命中锚点之外由该锚点自己的样本决定，
	// 否则锚点之间的大跨度无法判定。
	ok := make([]bool, len(pts))
	for i := range pts {
		ok[i] = pts[i].score <= set.Params.ExtendThreshold
	}
	// 从 seedStart 最近的命中样本向两侧扩展，允许 MaxExtendGap 个失配。
	seedIdx := 0
	bestD := math.MaxFloat64
	for i := range pts {
		if d := math.Abs(float64(pts[i].frame - seedStart)); d < bestD {
			bestD, seedIdx = d, i
		}
	}
	if !ok[seedIdx] {
		for i := range pts {
			if ok[i] {
				seedIdx = i
				break
			}
		}
	}
	lo := seedIdx
	gap := 0
	for lo-1 >= 0 {
		if ok[lo-1] {
			lo--
			gap = 0
			continue
		}
		if gap < set.Params.MaxExtendGap {
			gap++
			lo--
			continue
		}
		info.LoScore = math.Round(pts[lo-1].score*1000) / 1000
		info.ReasonLo = "score>extend_threshold"
		break
	}
	hi := seedIdx
	gap = 0
	for hi+1 < len(pts) {
		if ok[hi+1] {
			hi++
			gap = 0
			continue
		}
		if gap < set.Params.MaxExtendGap {
			gap++
			hi++
			continue
		}
		info.HiScore = math.Round(pts[hi+1].score*1000) / 1000
		info.ReasonHi = "score>extend_threshold"
		break
	}
	if info.ReasonLo == "" {
		info.ReasonLo = "template_edge"
	}
	if info.ReasonHi == "" {
		info.ReasonHi = "template_edge"
	}
	if info.ReasonHi == "template_edge" && hi == len(pts)-1 {
		info.EdgeHiTemplate = true
	}
	matched := 0
	for i := lo; i <= hi; i++ {
		if ok[i] {
			matched++
		}
	}
	info.Matched = matched
	info.LoFrame, info.HiFrame = pts[lo].frame, pts[hi].frame
	return info
}

func frameMAD(frames []byte, idx int, thumb []byte, n int) float64 {
	off := idx * n
	sum := 0
	for i := 0; i < n; i++ {
		d := int(frames[off+i]) - int(thumb[i])
		if d < 0 {
			d = -d
		}
		sum += d
	}
	return float64(sum) / float64(n)
}

// extendIntervalDense 用逐帧密帧做延展：从命中锚点所在的模板帧出发，向两侧逐帧比对，
// 首个超阈值（或越界）就停。返回的 LoFrame/HiFrame 是**块帧号**，因此调用方的 hi+1 就是精确终点。
//
// 与 extendInterval 的区别只在粒度：采样网格只能定位到「最后一个命中样本」，终点必然少 0–4 帧；
// 密帧逐帧可以落到真正的边界帧。代价是模板多存 5 倍帧（36s 广告 ≈ 279KB），延展多花 ~0.2ms/块。
func extendIntervalDense(set *MultiAnchorSet, frames []byte, frameCount int, blockFPS float64,
	origin, seedTplFrame int) ExtendInfo {
	info := ExtendInfo{LoFrame: -1, HiFrame: -1, SampleSpan: 1}
	n := set.Width * set.Height
	nt := len(set.Dense)
	if nt == 0 || blockFPS <= 0 {
		return info
	}
	ratio := blockFPS / set.FPS
	blk := func(k int) int { return origin + int(math.Round(float64(k)*ratio)) }
	score := func(k int) float64 {
		if k < 0 || k >= nt {
			return math.MaxFloat64
		}
		f := blk(k)
		if f < 0 || f >= frameCount {
			return math.MaxFloat64
		}
		if len(set.Dense[k].Thumb) != n {
			return math.MaxFloat64
		}
		return frameMAD(frames, f, set.Dense[k].Thumb, n)
	}
	// 取与锚点模板帧最近的、在块内可比的那个密帧作为种子
	seed := seedTplFrame
	if seed < 0 {
		seed = 0
	}
	if seed >= nt {
		seed = nt - 1
	}
	if score(seed) > set.Params.ExtendThreshold {
		found := -1
		for d := 1; d < nt && found < 0; d++ {
			if seed-d >= 0 && score(seed-d) <= set.Params.ExtendThreshold {
				found = seed - d
			} else if seed+d < nt && score(seed+d) <= set.Params.ExtendThreshold {
				found = seed + d
			}
		}
		if found < 0 {
			return info
		}
		seed = found
	}
	info.Samples = nt
	lo := seed
	gap := 0
	for lo-1 >= 0 {
		s := score(lo - 1)
		if s <= set.Params.ExtendThreshold {
			lo--
			gap = 0
			continue
		}
		if gap < set.Params.MaxExtendGap {
			gap++
			lo--
			continue
		}
		info.LoScore = math.Round(s*1000) / 1000
		info.ReasonLo = "score>extend_threshold"
		break
	}
	hi := seed
	gap = 0
	for hi+1 < nt {
		s := score(hi + 1)
		if s <= set.Params.ExtendThreshold {
			hi++
			gap = 0
			continue
		}
		if gap < set.Params.MaxExtendGap {
			gap++
			hi++
			continue
		}
		info.HiScore = math.Round(s*1000) / 1000
		info.ReasonHi = "score>extend_threshold"
		break
	}
	if info.ReasonLo == "" {
		info.ReasonLo = "template_edge"
	}
	if info.ReasonHi == "" {
		info.ReasonHi = "template_edge"
	}
	if info.ReasonHi == "template_edge" && hi == nt-1 {
		info.EdgeHiTemplate = true
	}
	matched := 0
	for k := lo; k <= hi; k++ {
		if score(k) <= set.Params.ExtendThreshold {
			matched++
		}
	}
	info.Matched = matched
	info.LoFrame = blk(lo)
	info.HiFrame = blk(hi)
	return info
}

func anchorByIndex(set *MultiAnchorSet, idx int) *MultiAnchor {
	for i := range set.Anchors {
		if set.Anchors[i].Index == idx {
			return &set.Anchors[i]
		}
	}
	return nil
}

func medianInt(v []int) int {
	if len(v) == 0 {
		return 0
	}
	s := append([]int(nil), v...)
	sort.Ints(s)
	return s[len(s)/2]
}

// scoreOrZero 避免把 MaxFloat64 写进 JSON（会让前端看到 +Inf）。
func scoreOrZero(v float64) float64 {
	if math.IsInf(v, 0) || math.IsNaN(v) || v > 1e9 {
		return -1
	}
	return math.Round(v*1000) / 1000
}

// DetectS7Control 复现报告 §9「修法 C」：命中即用锚点起点当广告起点，广告长度仍取
// tpl.Duration*fps。它只用于对照组：证明这条路线在 A 片第二个广告位上仍残留 12.24s 广告。
func DetectS7Control(tpl *AdTemplate, set *MultiAnchorSet, frames []byte, frameCount int, blockFPS float64) MultiAnchorHit {
	out := DetectMultiAnchor(set, frames, frameCount, blockFPS)
	if !out.Hit || tpl == nil {
		return out
	}
	adLen := int(math.Round(tpl.Duration * blockFPS))
	start := out.StartFrame
	for i := range out.Anchors {
		if out.Anchors[i].Index == out.BestAnchor {
			start = out.Anchors[i].StartFrame
			break
		}
	}
	end := start + adLen
	if end > frameCount {
		end = frameCount
	}
	out.StartFrame, out.EndFrame = start, end
	out.Length = end - start
	return out
}

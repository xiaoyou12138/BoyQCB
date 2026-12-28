package core

import (
	"math"
	"sort"
)

// cueBlockDefaults 缺省参数：与实测源站（svip.xgplay17/20 → AdFusion 插播）匹配。
//
//	win       cue 点没有落在任何块内时，允许的「块起点≈cue」容差（秒）
//	maxSec    cue 块（广告位）允许的最大总时长（秒）；正片块通常几十秒到数百秒
//	maxSegs   cue 块允许的最大片数
const (
	cueDefaultWindow   = 8.0
	cueDefaultMaxSec   = 35.0
	cueDefaultMaxSegs  = 5
	cueExtendMaxSegs   = 3   // 向后扩展合并的相邻短块，片数上限（正片块一般 5 片/20s 以上）
	cueExtendMaxDurGap = 8.0 // 相邻短块与 cue 的时间间隔上限（秒），超时视为正片
)

// FindAdsByCueBlock 按「插播时段（cue）+ 短块」识别广告，整块删除（1-based 段号闭区间）。
//
// 依据（2026-12 对 svip.xgplay17/20 四条真实片源的实测）：
//   - 广告固定插在两个 cue 点（约 10 分钟、约 30 分钟），每次十几到三十秒；
//   - 插播段自成 DISCONTINUITY 块，块很短（1~5 片、6~28 秒），正片块远长于此；
//   - 广告的起点时刻逐片漂移（597.0 / 597.7 / 598.8 / 596.9 秒…），
//     所以「固定时长指纹 / 固定起止秒」都不可复用，只有 cue 位置本身稳定。
//
// 判据只依赖播放列表（时长 + DISCONTINUITY），不下载、不解码：
//  1. 找包含 cue 的块（没有则取起点最接近 cue 且在 win 内的块）；
//  2. 该块须是短块（片数 ≤ maxSegs 且总时长 ≤ maxSec），否则判为「这一处没有插播」，不动；
//  3. 向后合并紧邻的短块（片数 ≤ cueExtendMaxSegs、间隔 ≤ cueExtendMaxDurGap、累计 ≤ maxSec），
//     覆盖「一次插播被源站拆成多个块」的形态（如 xgplay20 3000k 的 3 片块 + 2 片块）；
//  4. 末块（片尾）不参与判定，避免误删结尾。
//
// 与 shortblock / blockcut 的区别：后两者靠「孤立的极短块」在全片范围内找，
// 一旦源站每 5 片就插一个 DISCONTINUITY（xgplay20 3000k），全片都是短块，判据失效；
// 本模式用 cue 时段把候选限制到插播位，既能处理密集 DISCONTINUITY，也不会误删正片短块。
func FindAdsByCueBlock(segs []Segment, cues []float64, win, maxSec float64, maxSegs int) [][2]int {
	n := len(segs)
	if n < 2 || len(cues) == 0 {
		return nil
	}
	if win <= 0 {
		win = cueDefaultWindow
	}
	if maxSec <= 0 {
		maxSec = cueDefaultMaxSec
	}
	if maxSegs <= 0 {
		maxSegs = cueDefaultMaxSegs
	}

	// 1) 累计时间轴
	start := make([]float64, n)
	total := 0.0
	for i, sg := range segs {
		start[i] = total
		total += sg.Dur
	}

	// 2) DISCONTINUITY 分块
	type cueBlock struct {
		s, e int
		cnt  int
		dur  float64
	}
	blocks := make([]cueBlock, 0, 8)
	cur := cueBlock{s: 0}
	for i, sg := range segs {
		if sg.Disc && i > 0 {
			cur.e = i - 1
			blocks = append(blocks, cur)
			cur = cueBlock{s: i}
		}
		cur.cnt++
		cur.dur += sg.Dur
	}
	cur.e = n - 1
	blocks = append(blocks, cur)

	blockEnd := func(b cueBlock) float64 { return start[b.s] + b.dur }

	// 3) 逐个 cue 定位插播块
	hits := make([][2]int, 0, len(cues))
	used := make([]bool, len(blocks))
	for _, cue := range cues {
		if cue <= 0 || cue >= total {
			continue
		}
		// 候选：跨越 cue 的块 + 起点距 cue ≤ win 的块，按「起点离 cue 最近」排序后取第一个短块。
		// 只按「包含 cue」挑会在 cue 正好落在块边界时受浮点误差影响（如 4.0×150 累加出 599.99999），
		// 误挑到前一个正片块；用最近起点可以稳定落在插播块上。
		type cand struct {
			k int
			d float64
		}
		cands := make([]cand, 0, 4)
		for k, b := range blocks {
			if used[k] {
				continue
			}
			d := math.Abs(start[b.s] - cue)
			if (start[b.s] <= cue && cue < blockEnd(b)) || d <= win {
				cands = append(cands, cand{k: k, d: d})
			}
		}
		sort.Slice(cands, func(i, j int) bool { return cands[i].d < cands[j].d })
		bi := -1
		for _, c := range cands {
			if b := blocks[c.k]; b.cnt <= maxSegs && b.dur <= maxSec {
				bi = c.k
				break
			}
		}
		if bi < 0 {
			continue // 该处没有独立插播块（跨越 cue 的是长正片块）：不动
		}
		b := blocks[bi]
		used[bi] = true

		// 4) 向后合并被拆分的插播短块
		run := b
		for k := bi + 1; k < len(blocks); k++ {
			nb := blocks[k]
			if k == len(blocks)-1 {
				break // 片尾块不参与
			}
			if nb.cnt > cueExtendMaxSegs {
				break
			}
			if start[nb.s]-blockEnd(run) > cueExtendMaxDurGap {
				break
			}
			if run.dur+nb.dur > maxSec {
				break
			}
			run.e = nb.e
			run.dur += nb.dur
			used[k] = true
		}
		hits = append(hits, [2]int{segs[run.s].Idx, segs[run.e].Idx})
	}
	if len(hits) == 0 {
		return nil
	}
	sort.Slice(hits, func(i, j int) bool { return hits[i][0] < hits[j][0] })
	return MergeHits(hits)
}

// CueBlockDebug 返回 cue 定位结果，供测试/排查（不参与线上判定）
type CueBlockDebug struct {
	Cue       float64 `json:"cue"`
	BlockFrom int     `json:"block_from"`
	BlockTo   int     `json:"block_to"`
	BlockDur  float64 `json:"block_dur"`
	Accepted  bool    `json:"accepted"`
	Reason    string  `json:"reason"`
}

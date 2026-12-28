package core

// cue_selfsup.go：插播位（cueblock）段内定界的「自监督重复素材」规则。
//
// 背景（2026-12 对 52233 / 52234 / 53376 / 60785 四条真实片源逐帧复核后重写）：
//
//   - cueblock 只能粗定位「插播位在哪」（约 10 / 30 分钟的两个短 DISCONTINUITY 块）；
//   - 插播位块里的内容是**混的**：同一块里既有正片、又有广告，而且广告素材可能被切成
//     多段、位置逐片漂移。实测：
//     A 52233 块 150-151（27.7s）：正片 0-9.5 / 赌场广告 9.5-23.0 / 正片 23.0-27.7
//     B 52234 块 150-152（27.5s）：正片 0-11.0 / 赌场广告 11.0-23.5 / 正片 23.5-27.5
//     C 53376 块 150-151（28.0s）：正片 0-8.5  / 赌场广告 8.5-23.5  / 正片 23.5-28.0
//     D 60785 块 150-154（19.8s）：整块都是广告，而且 455-459 与它逐字节相同
//   - 上一版用「逐帧 PES 码率带猜边界」：正片亮/细节多的片段码率同样会冲到广告带以上，
//     猜出来的分界常落在正片中间（52234 的 150 段被裁到 3.66s，52233 的 150 段更糟——
//     保留了开头的广告、删掉了后面的正片）。**猜边界这条路不成立**。
//
// 新规则（只依赖内容本身，不需要人工模板）：
//
//  1. 广告素材是**跨插播位重复投放**的：同一支广告会同时出现在 10 分钟和 30 分钟两个
//     插播位里。正片不会这样重复（不同影片的插播位正片互不相同；实测 A/B/C 两个插播位
//     的正片帧互不相似）。
//  2. 于是把两个插播位的段全部解码成 32×18 灰度帧，跨插播位做逐帧最近邻匹配，找出
//     「连续重复 ≥ cueSSRunFrames 帧」的区间——这些区间就是广告素材，其余帧都是正片。
//  3. 只有被证明是重复素材的帧才会被删/裁；夹在正片中间的广告（媒体端点只能删前缀/后缀）
//     保守保留整段，宁可留广告也不删正片。
//  4. 边界一律向「多留一点」偏 cueSSKeepBiasSec：宁可留 0.1 秒广告，也不切到正片。

import (
	"context"
	"fmt"
	"math"
	"os"
	"sort"
	"strings"
	"time"
)

const (
	// CueSelfSupVersion 参与缓存键：算法改动后旧缓存自动失效。
	// v2：去掉 1 帧偏置、同插播位短空档补齐、边界吸附到视频硬切点。
	// v3：TS 负载带非 TS 前缀（PNG 占位图）时先剥掉前缀再解码，修复个别插播位首段解码失败导致的整块误判。
	// v4：新增站点级广告素材库（跨片复用素材）——两个插播位自监督确证的广告帧入库，
	//     单插播位短片（<30 分钟）与该库比对定界。
	CueSelfSupVersion = "cue-selfsup-v4"

	cueSSMaxDiff    = 8.0  // 32×18 灰度逐帧 MAD 阈值（与模板匹配同量级）
	cueSSSigMaxDiff = 6.0  // 帧签名（24 格均值）预筛阈值
	cueSSRunFrames  = 12   // 判定「同一素材」的最短连续帧（25fps≈0.5s）
	cueSSMaxDrift   = 2    // 两条时间轴允许的逐帧漂移（编码/丢帧）
	cueSSMaxGap     = 2    // 连续帧里允许跳过的帧数（编码差异导致个别帧不匹配）
	cueSSMaxBridge  = 25   // 极端平坦帧（纯黑/转场）最多可连续跳过多少帧
	cueSSMinTexture = 8.0  // 帧内灰度的标准差下限：更平坦的帧不参与匹配（黑场会误配）
	cueSSMinAdSec   = 0.40 // 短于该时长的「广告残段」并入正片，避免啃边
	// cueSSGapFillMax 同一插播位内，两段「已确认广告素材」之间 ≤ 该帧数的空档按广告补齐。
	// 广告素材会轮换：同一支广告在不同插播位里可能前半段一致、后半段换成另一条子素材
	// （实测 53551：两个插播位都出现同一支赌场广告，但中间各有 6 帧子素材不同，逐帧对不上
	// → 形成空档）。插播位块的结构是「正片前缀 + 广告 + 正片后缀」，广告块内部连续，
	// 所以两段已确认广告之间的短空档仍然是广告。
	cueSSGapFillMax = 150 // 6s@25fps
	// cueSSCutSnap 边界吸附到「视频硬切点」的搜索半径（帧）：
	// 广告与正片是两段不同素材，交界处必然是一个硬切（相邻帧 MAD 的局部峰）。
	// 把边界吸附到所在镜头的切点：不会多留一帧广告，也不会多切一帧正片。
	cueSSCutSnap = 3
	// cueSSRefineFrames 边界细化允许的最大外扩帧数（0.4s@25fps）：
	// 逐帧匹配只认「与另一插播位完全一致」的帧，素材末尾的静态 logo 卡/渐隐帧常常对不齐，
	// 会在边界处留下几帧广告。这里用「已确认广告帧 vs 已确认正片帧」做二次判别，
	// **只把边界处仍然明确属于广告侧的帧并入广告**（只多删广告，绝不多删正片）。
	cueSSRefineFrames = 8
	cueSSRefSpan      = 25   // 局部参考窗口：广告区间首/尾各取 1 秒（25fps）当作「这一处的素材长相」
	cueSSRefMaxDiff   = 6.0  // 外扩帧与局部参考的 MAD 上限（实测广告静态卡=0.0，硬切到正片=82）
	cueSSMinKeepSec   = 0.25 // 保留不足该时长视为碎片，整段按广告处理
	cueSSMaxFetchSec  = 64 << 20
)

// cueSigCols / cueSigRows 是帧签名网格：32×18 → 8×3 格，每格 4×6 像素。
const (
	cueSigCols = 8
	cueSigRows = 3
)

// cueSelfSupResult 一次插播位自监督定界的产物。
type cueSelfSupResult struct {
	Version  string
	Trims    map[int]SegmentTrim
	Drops    []int
	Hits     []SegmentRange
	Warnings []string
	// 审计：参与比对的段、判出的广告帧占比
	Compared []int
	AdFrac   map[int]float64
}

// cueGram 一段插播位的解码结果。
type cueGram struct {
	Idx    int     // 1-based 段号
	Dur    float64 // 播放列表时长
	FPS    float64
	Frames [][]byte
	Raw    []byte
	Name   string
}

// cueSig 帧签名：8×3 格块均值（0-255），用于 O(n×m) 比对的廉价预筛。
func cueSig(f []byte) [cueSigCols * cueSigRows]byte {
	var out [cueSigCols * cueSigRows]byte
	if len(f) != cueTrimW*cueTrimH {
		return out
	}
	cellW := cueTrimW / cueSigCols // 4
	cellH := cueTrimH / cueSigRows // 6
	for r := 0; r < cueSigRows; r++ {
		for c := 0; c < cueSigCols; c++ {
			sum, n := 0, 0
			for y := r * cellH; y < (r+1)*cellH; y++ {
				base := y * cueTrimW
				for x := c * cellW; x < (c+1)*cellW; x++ {
					sum += int(f[base+x])
					n++
				}
			}
			if n > 0 {
				out[r*cueSigCols+c] = byte(sum / n)
			}
		}
	}
	return out
}

func cueSigDist(a, b *[cueSigCols * cueSigRows]byte) float64 {
	sum := 0
	for i := range a {
		d := int(a[i]) - int(b[i])
		if d < 0 {
			d = -d
		}
		sum += d
	}
	return float64(sum) / float64(len(a))
}

// cueTextured 判断一帧是否有足够纹理：整帧灰度标准差低于阈值的（纯黑/淡入淡出/静态底色）
// 不参与素材匹配——它们彼此之间天然高度相似，会伪造出「重复素材」。
func cueTextured(f []byte) bool {
	if len(f) < 2 {
		return false
	}
	sum, sum2 := 0.0, 0.0
	for _, v := range f {
		x := float64(v)
		sum += x
		sum2 += x * x
	}
	n := float64(len(f))
	mean := sum / n
	variance := sum2/n - mean*mean
	if variance < 0 {
		variance = 0
	}
	return math.Sqrt(variance) >= cueSSMinTexture
}

// cueRepeatRuns 在两个帧序列里找「同一素材」的连续重复区间。
// 返回 {{aStart, aEnd, bStart, bEnd}}（帧号半开区间，已按 a 侧升序）。
func cueRepeatRuns(a, b [][]byte) [][4]int {
	if len(a) < cueSSRunFrames || len(b) < cueSSRunFrames {
		return nil
	}
	sigA := make([][cueSigCols * cueSigRows]byte, len(a))
	texA := make([]bool, len(a))
	for i := range a {
		sigA[i] = cueSig(a[i])
		texA[i] = cueTextured(a[i])
	}
	sigB := make([][cueSigCols * cueSigRows]byte, len(b))
	texB := make([]bool, len(b))
	for j := range b {
		sigB[j] = cueSig(b[j])
		texB[j] = cueTextured(b[j])
	}
	// 每帧在另一侧的最佳匹配（签名预筛 → 全帧 MAD 复核）
	bestJ := make([]int, len(a))
	bestD := make([]float64, len(a))
	for i := range a {
		bestJ[i] = -1
		bestD[i] = math.MaxFloat64
		if !texA[i] {
			continue
		}
		for j := range b {
			if !texB[j] {
				continue
			}
			if cueSigDist(&sigA[i], &sigB[j]) > cueSSSigMaxDiff {
				continue
			}
			d := grayMeanAbsDiff(a[i], b[j])
			if d <= cueSSMaxDiff && d < bestD[i] {
				bestD[i], bestJ[i] = d, j
			}
		}
	}
	// 把「单调递增、逐帧同速推进」的匹配串成连续区间
	var runs [][4]int
	i := 0
	for i < len(a) {
		if bestJ[i] < 0 {
			i++
			continue
		}
		start, startJ := i, bestJ[i]
		last, lastJ := i, bestJ[i]
		matched := 1
		gapTex, gapFlat := 0, 0
		k := i + 1
		for k < len(a) {
			j := bestJ[k]
			if j < 0 {
				if !texA[k] {
					// 平坦帧（黑场/转场）不参与匹配，允许连续跳过，但不能无限
					gapFlat++
					if gapFlat > cueSSMaxBridge {
						break
					}
					k++
					continue
				}
				// 有纹理却失配：只允许极短的断点（编码差异）
				gapTex++
				if gapTex > cueSSMaxGap {
					break
				}
				k++
				continue
			}
			dj := j - lastJ
			if dj < 0 || dj > cueSSMaxDrift+1 {
				break
			}
			last, lastJ = k, j
			matched++
			gapTex, gapFlat = 0, 0
			k++
		}
		if matched >= cueSSRunFrames {
			runs = append(runs, [4]int{start, last + 1, startJ, lastJ + 1})
		}
		i = last + 1
	}
	return runs
}

// cueGramFromRaw 把一段 TS 原始字节探针 + 解码成 32×18 灰度帧。
func (p *Parser) cueGramFromRaw(ctx context.Context, seg Segment, idx int, raw []byte) *cueGram {
	pr := probeCueTS(raw)
	fps := pr.FPS
	path, err := writeTempTS(raw)
	if err != nil {
		return nil
	}
	fr, err := p.decodeGray(ctx, path, 0, 0)
	_ = os.Remove(path)
	if err != nil || len(fr) < cueSSRunFrames {
		return nil
	}
	if fps <= 0 && seg.Dur > 0 {
		fps = math.Round(float64(len(fr))/seg.Dur*1000) / 1000
	}
	if fps <= 0 {
		return nil
	}
	return &cueGram{Idx: idx, Dur: seg.Dur, FPS: fps, Frames: fr, Raw: raw, Name: seg.Name}
}

// cueSelfSupGrams 并发抓取并解码指定段：每段一个 goroutine，抓取到达后立刻解码
// （下载与解码流水线并行，不再「全部下完再逐个解码」）。
func (p *Parser) cueSelfSupGrams(segs []Segment, idxs []int, base string) map[int]*cueGram {
	grams := make(map[int]*cueGram, len(idxs))
	if len(idxs) == 0 {
		return grams
	}
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Second)
	defer cancel()
	ch := make(chan *cueGram, len(idxs))
	span := StartSpan("cue.fetchDecode", "n", len(idxs))
	for _, idx := range idxs {
		go func(idx int) {
			u := segmentURL(base, segs[idx-1].Name)
			// 源站并发抓取偶发失败（重定向 token 偶发 403/连接抖动）：重试 2 次，
			// 避免一个段失败就把整个插播位打成「证据不足」（会退化为全量路径甚至漏删）。
			for attempt := 0; attempt < 3; attempt++ {
				if attempt > 0 {
					time.Sleep(time.Duration(attempt) * 200 * time.Millisecond)
				}
				raw, err := fetchTSResource(p.Client, u, p.UA, cueSSMaxFetchSec)
				if err == nil && len(raw) > 0 {
					if g := p.cueGramFromRaw(ctx, segs[idx-1], idx, raw); g != nil {
						ch <- g
						return
					}
				}
			}
			ch <- nil
		}(idx)
	}
	for range idxs {
		if g := <-ch; g != nil {
			grams[g.Idx] = g
		}
	}
	span.End("grams", len(grams))
	return grams
}

// cueSelfSupPods 抓取并解码全部插播位段（全量路径）。
func (p *Parser) cueSelfSupPods(segs []Segment, pods [][2]int, base string) ([][]*cueGram, map[int]bool) {
	need := map[int]bool{}
	for _, pod := range pods {
		for i := pod[0]; i <= pod[1]; i++ {
			if i >= 1 && i <= len(segs) {
				need[i] = true
			}
		}
	}
	if len(need) < 2 {
		return nil, need
	}
	idxs := make([]int, 0, len(need))
	for idx := range need {
		idxs = append(idxs, idx)
	}
	grams := p.cueSelfSupGrams(segs, idxs, base)

	grouped := make([][]*cueGram, 0, len(pods))
	for _, pod := range pods {
		list := make([]*cueGram, 0, pod[1]-pod[0]+1)
		for i := pod[0]; i <= pod[1]; i++ {
			if g := grams[i]; g != nil {
				list = append(list, g)
			}
		}
		if len(list) > 0 {
			grouped = append(grouped, list)
		}
	}
	return grouped, need
}

// refineCuePods 对全部插播位做「跨插播位重复素材」定界（不读写站点素材库，供测试/兼容调用）。
func (p *Parser) refineCuePods(segs []Segment, pods [][2]int, base string) *cueSelfSupResult {
	return p.refineCuePodsEx(segs, pods, base, "")
}

// refineCuePodsEx 是 refineCuePods 的完整版：
//   - 两个及以上插播位：跨插播位重复素材自监督（快速路径优先，证据不足回落全量路径），
//     并把确证过的广告帧写入站点素材库（subdir 非空时）；
//   - 只有一个插播位：自监督无法自证，改用「站点广告素材库」跨片比对定界
//     （素材库没有可匹配素材时返回 nil → 调用方保守保留整块）；
//   - subdir 为空表示不读写素材库（单测用）。
func (p *Parser) refineCuePodsEx(segs []Segment, pods [][2]int, base, subdir string) *cueSelfSupResult {
	if len(pods) < 2 {
		if len(pods) == 1 && strings.TrimSpace(subdir) != "" {
			if res := p.refineCuePodByLibrary(segs, pods[0], base, subdir); res != nil {
				StartSpan("cue.library").End("trims", len(res.Trims), "drops", len(res.Drops))
				return res
			}
		}
		return nil
	}
	if len(pods) == 2 && pods[0][0] < pods[0][1] && pods[1][0] < pods[1][1] {
		if res, learn, ok := p.refineCuePodsFast(segs, pods, base); ok {
			StartSpan("cue.fastPath").End("trims", len(res.Trims), "drops", len(res.Drops))
			if strings.TrimSpace(subdir) != "" {
				p.cueLibLearn(subdir, learn)
			}
			return res
		}
	}
	res, learn := p.refineCuePodsFull(segs, pods, base)
	if strings.TrimSpace(subdir) != "" {
		p.cueLibLearn(subdir, learn)
	}
	return res
}

// refineCuePodsFast 只取每个插播位的首段与末段做跨位匹配：
//   - 首段配对：共同的重复素材从「广告起点」开始 → 得到两处首段的起点帧；
//   - 末段配对：共同的重复素材到「广告终点」结束 → 得到两处末段的终点帧；
//   - 广告块在插播位内连续：首段 [起点,段尾)、中间段整段、末段 [0,终点) 都是广告。
func (p *Parser) refineCuePodsFast(segs []Segment, pods [][2]int, base string) (*cueSelfSupResult, [][]byte, bool) {
	f0, l0 := pods[0][0], pods[0][1]
	f1, l1 := pods[1][0], pods[1][1]
	grams := p.cueSelfSupGrams(segs, []int{f0, l0, f1, l1}, base)
	gf0, gl0, gf1, gl1 := grams[f0], grams[l0], grams[f1], grams[l1]
	if gf0 == nil || gl0 == nil || gf1 == nil || gl1 == nil {
		return nil, nil, false
	}
	firstRuns := cueRepeatRuns(gf0.Frames, gf1.Frames)
	if len(firstRuns) == 0 {
		return nil, nil, false
	}
	fr := firstRuns[0]
	start0, start1 := fr[0], fr[2]
	if start0 >= len(gf0.Frames) || start1 >= len(gf1.Frames) {
		return nil, nil, false
	}
	lastRuns := cueRepeatRuns(gl0.Frames, gl1.Frames)
	if len(lastRuns) == 0 {
		return nil, nil, false
	}
	lr := lastRuns[len(lastRuns)-1]
	end0, end1 := lr[1], lr[3]
	if end0 <= 0 || end1 <= 0 || end0 > len(gl0.Frames) || end1 > len(gl1.Frames) {
		return nil, nil, false
	}
	res := &cueSelfSupResult{Version: CueSelfSupVersion, Trims: map[int]SegmentTrim{}, AdFrac: map[int]float64{}}
	for i := f0; i <= l0; i++ {
		res.Compared = append(res.Compared, i)
	}
	for i := f1; i <= l1; i++ {
		res.Compared = append(res.Compared, i)
	}
	sort.Ints(res.Compared)

	adFrames := map[int][]bool{
		f0: make([]bool, len(gf0.Frames)),
		l0: make([]bool, len(gl0.Frames)),
		f1: make([]bool, len(gf1.Frames)),
		l1: make([]bool, len(gl1.Frames)),
	}
	markFrames(adFrames[f0], start0, len(gf0.Frames))
	markFrames(adFrames[l0], 0, end0)
	markFrames(adFrames[f1], start1, len(gf1.Frames))
	markFrames(adFrames[l1], 0, end1)
	for i := f0 + 1; i < l0; i++ {
		res.Drops = append(res.Drops, i)
		res.AdFrac[i] = 1
	}
	for i := f1 + 1; i < l1; i++ {
		res.Drops = append(res.Drops, i)
		res.AdFrac[i] = 1
	}
	grouped := [][]*cueGram{{gf0, gl0}, {gf1, gl1}}
	p.decideCueFrames(res, grouped, adFrames, segs, base, "广告判定依据：跨插播位重复投放的素材")
	// 素材库学习帧：两个插播位首/末段里已确证的广告帧（经细化/切点吸附后的最终标记）
	var learn [][]byte
	for _, pair := range []struct {
		g  *cueGram
		fl []bool
	}{{gf0, adFrames[f0]}, {gl0, adFrames[l0]}, {gf1, adFrames[f1]}, {gl1, adFrames[l1]}} {
		for i, v := range pair.fl {
			if v && i < len(pair.g.Frames) {
				learn = append(learn, pair.g.Frames[i])
			}
		}
	}
	res.Drops = uniqueInts(res.Drops)
	sort.Ints(res.Drops)
	sort.Slice(res.Hits, func(i, j int) bool {
		if res.Hits[i].Index != res.Hits[j].Index {
			return res.Hits[i].Index < res.Hits[j].Index
		}
		return res.Hits[i].Start < res.Hits[j].Start
	})
	return res, learn, true
}

// decideCueFrames 对已标记的边界段做「局部细化 → 硬切点吸附 → 逐段决策」。
// reason 非空且确有删/裁时写入 warnings（说明本次判定依据）。
func (p *Parser) decideCueFrames(res *cueSelfSupResult, grouped [][]*cueGram, adFrames map[int][]bool, segs []Segment, base, reason string) {
	trimmedAny := false
	for _, idx := range res.Compared {
		g := findGram(grouped, idx)
		if g == nil {
			continue
		}
		ad := adFrames[idx]
		if len(ad) == 0 {
			continue
		}
		// 边界细化：先按局部参考把同素材的帧收进广告区间，再吸附到视频硬切点
		refineCueFlags(g.Frames, ad)
		snapCueToCuts(g.Frames, ad)
		c := 0
		for _, v := range ad {
			if v {
				c++
			}
		}
		res.AdFrac[idx] = float64(c) / float64(len(ad))

		trim, drop, warn := decideCueSegment(ad, g.FPS, segs[idx-1], base)
		switch {
		case drop:
			res.Drops = append(res.Drops, idx)
		case trim != nil:
			res.Trims[idx] = *trim
			res.Hits = append(res.Hits, SegmentRange{Index: idx,
				Start: round3(float64(trim.StartFrame) / g.FPS),
				End:   round3(float64(trim.EndFrame) / g.FPS), Kind: "cue-keep"})
			trimmedAny = true
		case warn != "":
			res.Warnings = append(res.Warnings, warn)
		}
	}
	if len(res.Drops) > 0 || trimmedAny || len(res.Trims) > 0 {
		if reason != "" {
			res.Warnings = append(res.Warnings, reason)
		}
	}
}

// refineCuePodsFull 全量路径：下载并解码插播位内全部段后做跨位匹配。
func (p *Parser) refineCuePodsFull(segs []Segment, pods [][2]int, base string) (*cueSelfSupResult, [][]byte) {
	grouped, need := p.cueSelfSupPods(segs, pods, base)
	res := &cueSelfSupResult{Version: CueSelfSupVersion, Trims: map[int]SegmentTrim{},
		AdFrac: map[int]float64{}}
	for _, g := range grouped {
		for _, gram := range g {
			res.Compared = append(res.Compared, gram.Idx)
		}
	}
	sort.Ints(res.Compared)
	// 可用插播位不足 2 个 → 没有「跨位重复」证据：一律原样保留（宁可留广告，不删正片）
	if len(grouped) < 2 {
		return res, nil
	}

	// 每个段被「其它插播位的重复素材」命中的帧
	adFrames := make(map[int][]bool, len(need))
	for idx := range need {
		if g := findGram(grouped, idx); g != nil {
			adFrames[idx] = make([]bool, len(g.Frames))
		}
	}
	for i := 0; i < len(grouped); i++ {
		for j := i + 1; j < len(grouped); j++ {
			for _, ga := range grouped[i] {
				for _, gb := range grouped[j] {
					for _, run := range cueRepeatRuns(ga.Frames, gb.Frames) {
						markFrames(adFrames[ga.Idx], run[0], run[1])
						markFrames(adFrames[gb.Idx], run[2], run[3])
					}
				}
			}
		}
	}
	// 同一插播位内：两段已确认广告之间的短空档按广告补齐（素材轮换导致逐帧对不上）
	fillCuePodGaps(grouped, adFrames)

	p.decideCueFrames(res, grouped, adFrames, segs, base, "广告判定依据：跨插播位重复投放的素材")
	// 素材库学习帧：第一个插播位内已确证的广告帧（按段序拼接 = 素材时间顺序）
	var learn [][]byte
	for i := pods[0][0]; i <= pods[0][1]; i++ {
		g := findGram(grouped, i)
		if g == nil {
			continue
		}
		for k, v := range adFrames[i] {
			if v && k < len(g.Frames) {
				learn = append(learn, g.Frames[k])
			}
		}
	}
	res.Drops = uniqueInts(res.Drops)
	sort.Ints(res.Drops)
	sort.Slice(res.Hits, func(i, j int) bool {
		if res.Hits[i].Index != res.Hits[j].Index {
			return res.Hits[i].Index < res.Hits[j].Index
		}
		return res.Hits[i].Start < res.Hits[j].Start
	})
	return res, learn
}

func findGram(grouped [][]*cueGram, idx int) *cueGram {
	for _, g := range grouped {
		for _, gram := range g {
			if gram.Idx == idx {
				return gram
			}
		}
	}
	return nil
}

// fillCuePodGaps 在同一个插播位（按段号顺序拼起来的时间轴）内，把两段已确认广告之间
// 不超过 cueSSGapFillMax 帧的空档标成广告。
// 依据：插播位块 = 正片前缀 + 广告 + 正片后缀，广告块内部连续；空档只可能来自
// 素材轮换（同一支广告在两个插播位里换了一条子素材，逐帧对不上）。
// 只填空档、不碰前缀/后缀，所以不会把正片标成广告。
func fillCuePodGaps(pods [][]*cueGram, adFrames map[int][]bool) {
	type pos struct{ idx, off int }
	for _, pod := range pods {
		total := 0
		for _, g := range pod {
			total += len(g.Frames)
		}
		if total == 0 {
			continue
		}
		flat := make([]bool, total)
		owner := make([]pos, total)
		off := 0
		for _, g := range pod {
			fl := adFrames[g.Idx]
			for i := range g.Frames {
				flat[off+i] = fl != nil && i < len(fl) && fl[i]
				owner[off+i] = pos{g.Idx, i}
			}
			off += len(g.Frames)
		}
		lastEnd := -1
		for i := 0; i < total; {
			if !flat[i] {
				i++
				continue
			}
			s := i
			for i < total && flat[i] {
				i++
			}
			e := i
			if lastEnd >= 0 && s-lastEnd <= cueSSGapFillMax {
				for k := lastEnd; k < s; k++ {
					flat[k] = true
				}
			}
			lastEnd = e
		}
		for k, v := range flat {
			if !v {
				continue
			}
			if fl := adFrames[owner[k].idx]; fl != nil && owner[k].off < len(fl) {
				fl[owner[k].off] = true
			}
		}
	}
}

// snapCueToCuts 把广告区间两端吸附到「视频硬切点」。
//
// 硬切点定义与测试页「列出切点」一致：相邻帧 32×18 灰度 MAD ≥ cutMinScore 且为局部峰。
// 广告与正片是两段不同素材，交界处必然是硬切。逐帧素材匹配可能因为渐隐/素材轮换
// 在边界处差几帧，这里把它对齐到所在镜头的切点：
//   - 起点：取 [start-cueSSCutSnap, start] 内离 start 最近的硬切点（该镜头真正的第一帧）；
//   - 终点：取 [end, end+cueSSCutSnap] 内离 end 最近的硬切点（下一镜头真正的第一帧）。
//
// 只向外扩到切点，不会把广告区间往里缩 —— 不会因为吸附而多留广告帧。
func snapCueToCuts(frames [][]byte, flags []bool) {
	n := len(frames)
	if n < 3 || len(flags) != n {
		return
	}
	diff := make([]float64, n)
	for i := 1; i < n; i++ {
		diff[i] = grayMeanAbsDiff(frames[i], frames[i-1])
	}
	cutAt := func(i int) bool {
		if i <= 0 || i >= n || diff[i] < cutMinScore {
			return false
		}
		if i > 1 && diff[i] < diff[i-1] {
			return false
		}
		if i < n-1 && diff[i] <= diff[i+1] {
			return false
		}
		return true
	}
	type span struct{ s, e int }
	var runs []span
	for i := 0; i < n; {
		if !flags[i] {
			i++
			continue
		}
		s := i
		for i < n && flags[i] {
			i++
		}
		runs = append(runs, span{s, i})
	}
	for _, r := range runs {
		// 起点：向前找最近的硬切点（≥ start-snap）
		if r.s > 0 {
			for c := r.s; c >= r.s-cueSSCutSnap && c >= 1; c-- {
				if cutAt(c) {
					for k := c; k < r.s; k++ {
						flags[k] = true
					}
					break
				}
			}
		}
		// 终点：向后找最近的硬切点（≤ end+snap）
		if r.e < n {
			for c := r.e; c <= r.e+cueSSCutSnap && c < n; c++ {
				if cutAt(c) {
					for k := r.e; k < c; k++ {
						flags[k] = true
					}
					break
				}
			}
		}
	}
}

// refineCueFlags 把广告区间两端「仍然属于同一处素材」的帧并入广告（最多 cueSSRefineFrames 帧）。
//
// 判据是**局部**参考：拿该广告区间自己的首/尾 1 秒当参考，与紧邻的帧比 MAD。
// 逐帧匹配只认「与另一插播位完全一致」的帧，素材末尾的静态 logo 卡（或重复帧）常常对不齐，
// 会在边界处留几帧广告；实测 52233 的 452 段边界前两帧与广告尾段 MAD=0.00，
// 而硬切到正片的第一帧 MAD=82.44，用局部参考能一刀切干净。
// 只有当某帧与该广告区域的素材几乎一样（MAD ≤ cueSSRefMaxDiff）才外扩，
// 因此只会多删广告，不会多删正片；一旦不像就立刻停。
func refineCueFlags(frames [][]byte, flags []bool) {
	n := len(flags)
	if n == 0 || n != len(frames) {
		return
	}
	for i := 0; i < n; {
		if !flags[i] {
			i++
			continue
		}
		start := i
		for i < n && flags[i] {
			i++
		}
		end := i // 半开区间 [start,end)
		// 尾侧：参考 = 广告区间最后 1 秒
		tailRef := frames[maxInt(start, end-cueSSRefSpan):end]
		end0 := end
		for ext := 0; ext < cueSSRefineFrames && end0+ext < n; ext++ {
			f := frames[end0+ext]
			if !cueTextured(f) || minDistTo(f, tailRef) > cueSSRefMaxDiff {
				break
			}
			flags[end0+ext] = true
			end++
		}
		// 首侧：参考 = 广告区间开头 1 秒
		headRef := frames[start:minInt(end, start+cueSSRefSpan)]
		start0 := start
		for ext := 0; ext < cueSSRefineFrames && start0-1-ext >= 0; ext++ {
			f := frames[start0-1-ext]
			if !cueTextured(f) || minDistTo(f, headRef) > cueSSRefMaxDiff {
				break
			}
			flags[start0-1-ext] = true
			start--
		}
	}
}

// decideCueSegment 根据逐帧「重复素材=广告」标记决定单段的处理方式：
//   - trim 非 nil：只保留该帧区间（广告在段首→保后缀，广告在段尾→保前缀）；
//   - drop=true：整段都是广告（或剩下的正片不足 cueSSMinKeepSec）；
//   - 两者都不给：保留整段（广告被正片包在中间时宁可留广告，也不删正片）。
func decideCueSegment(flags []bool, fps float64, seg Segment, base string) (*SegmentTrim, bool, string) {
	runs := frameRuns(flags, fps)
	n := len(flags)
	switch {
	case len(runs) == 0:
		return nil, false, ""
	case len(runs) > 1:
		return nil, false, fmt.Sprintf("第 %d 段广告被正片分隔成 %d 处，媒体端点只能删前缀/后缀，整段保留",
			seg.Idx, len(runs))
	}
	run := runs[0]
	switch {
	case run[0] == 0 && run[1] >= n:
		return nil, true, ""
	case run[0] == 0:
		// 广告在段首：只保留后缀，起点就是下一镜头的第一帧（边界已吸附到硬切点）
		start := run[1]
		if float64(n-start)/fps < cueSSMinKeepSec {
			return nil, true, ""
		}
		tr := newSegmentTrim(seg.Idx, segmentURL(base, seg.Name), start, n, n, fps)
		return &tr, false, ""
	case run[1] >= n:
		// 广告在段尾：只保留前缀，终点就是广告镜头的第一帧（边界已吸附到硬切点）
		end := run[0]
		if float64(end)/fps < cueSSMinKeepSec {
			return nil, true, ""
		}
		tr := newSegmentTrim(seg.Idx, segmentURL(base, seg.Name), 0, end, n, fps)
		return &tr, false, ""
	default:
		return nil, false, fmt.Sprintf("第 %d 段的广告夹在正片中间（%.2fs-%.2fs），整段保留以免删掉正片",
			seg.Idx, float64(run[0])/fps, float64(run[1])/fps)
	}
}

func markFrames(flags []bool, from, to int) {
	if flags == nil {
		return
	}
	if from < 0 {
		from = 0
	}
	if to > len(flags) {
		to = len(flags)
	}
	for i := from; i < to; i++ {
		flags[i] = true
	}
}

// frameRuns 把逐帧标记合并成区间（帧号半开），并把短于 cueSSMinAdSec 的碎片丢掉。
func frameRuns(flags []bool, fps float64) [][2]int {
	if len(flags) == 0 || fps <= 0 {
		return nil
	}
	minFrames := int(math.Round(cueSSMinAdSec * fps))
	if minFrames < 3 {
		minFrames = 3
	}
	var out [][2]int
	i := 0
	for i < len(flags) {
		if !flags[i] {
			i++
			continue
		}
		start := i
		for i < len(flags) && flags[i] {
			i++
		}
		if i-start >= minFrames {
			out = append(out, [2]int{start, i})
		}
	}
	return out
}

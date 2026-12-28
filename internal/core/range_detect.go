package core

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

type rangeBlock struct {
	Start int
	End   int // inclusive segment index in segs (0-based)
}

type rangeBlockMedia struct {
	Frames     []byte
	FrameCount int
	FPS        float64
	SegFrames  []int
}

// MatchAdTemplate 在连续帧流中搜索模板。返回最佳起点帧、平均灰度绝对差（0..255）及是否低于阈值。
// fps 为候选 TS 的帧率；模板按秒采样，因此允许两处广告的帧率相同或被重新封装。
func MatchAdTemplate(tpl *AdTemplate, frames []byte, frameCount int, fps float64) (int, float64, bool) {
	if tpl == nil || len(tpl.Samples) == 0 || fps <= 0 || frameCount <= 0 {
		return -1, math.MaxFloat64, false
	}
	w, h := tpl.Width, tpl.Height
	if w <= 0 || h <= 0 {
		w, h = templateThumbW, templateThumbH
	}
	n := w * h
	if len(frames) != frameCount*n {
		return -1, math.MaxFloat64, false
	}
	adLen := int(math.Round(tpl.Duration * fps))
	if adLen <= 0 || adLen > frameCount {
		return -1, math.MaxFloat64, false
	}
	bestScore := math.MaxFloat64
	bestStart := -1
	for start := 0; start+adLen <= frameCount; start++ {
		sum := 0
		valid := true
		for _, sm := range tpl.Samples {
			if len(sm.Thumb) != n {
				valid = false
				break
			}
			ci := start + int(math.Round(sm.Time*fps))
			if ci < 0 || ci >= frameCount {
				valid = false
				break
			}
			off := ci * n
			for i := 0; i < n; i++ {
				d := int(frames[off+i]) - int(sm.Thumb[i])
				if d < 0 {
					d = -d
				}
				sum += d
			}
		}
		if !valid {
			continue
		}
		score := float64(sum) / float64(len(tpl.Samples)*n)
		if score < bestScore {
			bestScore = score
			bestStart = start
		}
	}
	if bestStart < 0 || bestScore > templateMaxDiff {
		return -1, bestScore, false
	}
	return bestStart, bestScore, true
}

// shortDiscBlocks 返回 DISCONTINUITY 分隔出的短块（以及首个块）。长正片块不会进入模板提取，
// 使检测成本只与少量候选块有关，而不是随整部片的总时长线性增长。
func shortDiscBlocks(segs []Segment, maxSec float64) []rangeBlock {
	if len(segs) == 0 {
		return nil
	}
	starts := make([]int, 0, 8)
	for i := range segs {
		if i == 0 || segs[i].Disc {
			starts = append(starts, i)
		}
	}
	out := make([]rangeBlock, 0, len(starts))
	for k, st := range starts {
		en := len(segs) - 1
		if k+1 < len(starts) {
			en = starts[k+1] - 1
		}
		if en < st {
			continue
		}
		d := 0.0
		for i := st; i <= en; i++ {
			d += segs[i].Dur
		}
		if d > 0 && d <= maxSec {
			out = append(out, rangeBlock{Start: st, End: en})
		}
	}
	return out
}

// detectRangeAds 使用站点已学习的视觉模板定位段内广告。
// 只在短 DISCONTINUITY 块内查找；需要下载并低分辨率解码候选块，存在模板时才会启用。
func (p *Parser) detectRangeAds(segs []Segment, site *Site, base string) *RangeDetectResult {
	res, _ := p.detectRangeAdsEx(segs, site, base, false, 0)
	return res
}

// detectRangeAdsBudget 同 detectRangeAds，但限制整次扫描的墙钟预算。
// 预算用尽时返回「已扫过的部分结果」并置 Incomplete，调用方据此决定是否转后台继续。
func (p *Parser) detectRangeAdsBudget(segs []Segment, site *Site, base string, budget time.Duration) *RangeDetectResult {
	res, _ := p.detectRangeAdsEx(segs, site, base, false, budget)
	return res
}

// detectRangeAdsFast 只尝试「大量短块 + 重复内容 HEAD 预筛」的快速路径。
// handled=false 表示没有可靠的重复候选/候选未命中，调用方应把完整扫描放到后台，
// 不要把整片逐块解码堵在同步请求上。
func (p *Parser) detectRangeAdsFast(segs []Segment, site *Site, base string) (*RangeDetectResult, bool) {
	return p.detectRangeAdsEx(segs, site, base, true, fastScanBudget)
}

func (p *Parser) detectRangeAdsEx(segs []Segment, site *Site, base string, fastOnly bool, budget time.Duration) (*RangeDetectResult, bool) {
	if p == nil || site == nil || len(site.AdTemplates) == 0 || len(segs) == 0 {
		return nil, false
	}
	spanAll := StartSpan("range.detect", "segs", len(segs), "templates", len(site.AdTemplates))
	defer func() { spanAll.End() }()
	blkSpan := StartSpan("shortDiscBlocks", "segs", len(segs), "maxSec", rangeMaxBlockSec)
	blocks := shortDiscBlocks(segs, rangeMaxBlockSec)
	blkSpan.End("blocks", len(blocks))
	// 预筛顺序：先用「重复内容」HEAD 预筛（同一片里广告素材重复出现，覆盖面最好）；
	// 找不到重复时退到「播放列表时长」预筛（只覆盖广告只出现一次、或块结构与模板时长对得上的片源）。
	// 两者都只是缩小候选，命中与否仍由真实解码 + 模板比对决定；都不可用时由调用方决定是否后台全量扫描。
	if len(blocks) >= rangePrefilterMinBlocks {
		if plan, ok := p.planRangePrefilter(segs, blocks, base, site); ok {
			if res, ok := p.scanPrefilterPlan(segs, plan, site, base, "duplicate-head", budget); ok {
				return res, true
			}
		}
		if plan, ok := planRangeDurationPrefilter(segs, blocks, site); ok {
			if res, ok := p.scanPrefilterPlan(segs, plan, site, base, "duration", budget); ok {
				return res, true
			}
		}
	}
	if fastOnly {
		return nil, false
	}
	return p.detectRangeAdsBlocksBudget(segs, blocks, site, base, budget), true
}

// scanPrefilterPlan 只解码候选块里的代表块（内容等价块合并），命中后把精确区间复制回等价块。
// 返回 ok=false 表示这批候选没有命中或解码出错，调用方应继续下一种预筛或退回后台全量扫描。
func (p *Parser) scanPrefilterPlan(segs []Segment, plan *rangePrefilterPlan, site *Site, base, mode string, budget time.Duration) (*RangeDetectResult, bool) {
	pfSpan := StartSpan("range.prefilter", "mode", mode, "stage", plan.info.Stage,
		"total", plan.info.TotalBlocks, "candidates", plan.info.CandidateBlocks,
		"sampled", plan.info.SampledSegments, "duplicate_groups", plan.info.DuplicateGroups)
	scanBlocks := plan.candidates
	equiv := map[rangeBlock][]rangeBlock(nil)
	if reps, eq, ok := p.collapseEquivalentBlocks(segs, plan.candidates, base); ok && len(reps) > 0 {
		scanBlocks, equiv = reps, eq
	}
	plan.info.ScannedBlocks = len(scanBlocks)
	res := p.detectRangeAdsBlocksBudget(segs, scanBlocks, site, base, budget)
	if res == nil || len(res.BlockSegments) == 0 || len(res.Errors) > 0 || res.Incomplete {
		pfSpan.End("handled", false)
		return nil, false
	}
	expandEquivalentRangeResult(res, equiv, segs, base)
	res.Prefilter = plan.info
	pfSpan.End("handled", true, "scanned", len(scanBlocks), "trims", len(res.Trims), "drops", len(res.Drops))
	return res, true
}

// rangeScanBatchBlocks 是「一次抓取+解码」的块数上限。
// 既控制内存峰值（每块 ~4MB 原始 TS，分批后峰值≈批大小×块字节），
// 也让时间预算能在批与批之间生效：超时立刻返回部分结果，而不是等整片跑完。
const rangeScanBatchBlocks = 8

// detectRangeAdsBlocks 对给定候选块执行完整的抓取/解码/模板匹配（无时间预算）。
func (p *Parser) detectRangeAdsBlocks(segs []Segment, blocks []rangeBlock, site *Site, base string) *RangeDetectResult {
	return p.detectRangeAdsBlocksBudget(segs, blocks, site, base, 0)
}

// detectRangeAdsBlocksBudget 同上，但 budget>0 时会在批与批之间检查预算；
// 超时返回已扫过的结果并置 Incomplete（剩余块留给定调用方后台继续）。
func (p *Parser) detectRangeAdsBlocksBudget(segs []Segment, blocks []rangeBlock, site *Site, base string, budget time.Duration) *RangeDetectResult {
	res := &RangeDetectResult{Trims: map[int]SegmentTrim{}}
	// 块级码率闸门（默认关闭）：只决定「这块要不要抓取/解码」，不参与最终判定。
	// 关闭时 planRangeGate 返回 nil、pendingBlocks 原样返回 blocks，后续路径与原先逐语句一致。
	gate := p.planRangeGate(segs, blocks, base, site)
	pending := gate.pendingBlocks(blocks)
	if gate != nil {
		for _, blk := range blocks {
			if sk, ok := gate.skip(blk); ok {
				res.GateSkips = append(res.GateSkips, *sk)
			}
		}
	}
	deadline := time.Time{}
	if budget > 0 {
		deadline = time.Now().Add(budget)
	}
	// S2：候选块统一先抓取+零解码取帧数，再用一次 pipe 解码（失败逐块、再逐段降级）。
	for start := 0; start < len(pending); start += rangeScanBatchBlocks {
		end := start + rangeScanBatchBlocks
		if end > len(pending) {
			end = len(pending)
		}
		chunk := pending[start:end]
		medias, medErrs := p.readRangeBlocks(segs, chunk, base, site.CacheSubdir)
		p.applyRangeBlockResults(res, segs, site, base, chunk, medias, medErrs)
		if !deadline.IsZero() && end < len(pending) && time.Now().After(deadline) {
			res.Incomplete = true
			StartSpan("range.budgetStop").End("scanned", end, "total", len(pending))
			break
		}
	}
	if gate != nil {
		res.Gate = gate.info
	}
	// 失败面过大时不做「保守整段丢弃」：一个源站把段请求全 403/断连时，
	// 旧策略会把整片都删掉（用户侧就是「净化后什么都不剩」）。这里只在大面积失败时放弃丢弃，
	// 小范围失败（个别块）仍按既有策略保守丢弃——那是真的「这块内容不可知」。
	consideredSegs := 0
	for _, blk := range pending {
		consideredSegs += blk.End - blk.Start + 1
	}
	if failed := len(res.FallbackDrops); failed >= 20 && failed*2 >= consideredSegs {
		res.Errors = append(res.Errors, fmt.Sprintf(
			"候选块抓取失败比例过高（%d/%d 段），已放弃整段丢弃以免删掉整片", failed, consideredSegs))
		res.FallbackDrops = nil
	}
	res.Drops = uniqueInts(res.Drops)
	res.FallbackDrops = uniqueInts(res.FallbackDrops)
	res.BlockSegments = uniqueInts(res.BlockSegments)
	if len(res.Trims) == 0 && len(res.Drops) == 0 && len(res.FallbackDrops) == 0 && len(res.Errors) == 0 &&
		len(res.GateSkips) == 0 {
		return nil
	}
	return res
}

// applyRangeBlockResults 处理一批候选块的解码结果（原 detectRangeAdsBlocks 的循环体）。
func (p *Parser) applyRangeBlockResults(res *RangeDetectResult, segs []Segment, site *Site, base string,
	pending []rangeBlock, medias []*rangeBlockMedia, medErrs []error) {
	for bi, blk := range pending {
		spanBlk := StartSpan("range.block", "from", segs[blk.Start].Idx, "to", segs[blk.End].Idx,
			"segs", blk.End-blk.Start+1)
		var media *rangeBlockMedia
		var err error
		if bi < len(medias) && bi < len(medErrs) {
			media, err = medias[bi], medErrs[bi]
		} else {
			err = fmt.Errorf("候选块解码结果缺失")
		}
		if err != nil || media == nil {
			if err == nil {
				err = fmt.Errorf("候选块没有视频帧")
			}
			spanBlk.End("err", err.Error())
			res.Errors = append(res.Errors, fmt.Sprintf("%d-%d: %v", segs[blk.Start].Idx, segs[blk.End].Idx, err))
			// 失败时保守整块丢弃，宁可少一段，也不把未验证的广告留在净化流里。
			for i := blk.Start; i <= blk.End; i++ {
				res.FallbackDrops = append(res.FallbackDrops, segs[i].Idx)
			}
			continue
		}
		spanBlk.Attr("frames", media.FrameCount).Attr("fps", media.FPS)
		// 一个块里可能有**多支不同素材**的广告（本项目实测：同一 27s 块里既有应用商店广告、
		// 又有「澳门新葡京」赌场广告）。因此不能只取「分数最好的那一支」——那会漏掉其余的。
		// 这里把所有命中的模板都收下来，按分数从好到差贪心挑选「互不重叠」的区间。
		type adHit struct {
			tpl        int
			start, end int
			score      float64
		}
		hits := make([]adHit, 0, len(site.AdTemplates))
		for ti := range site.AdTemplates {
			// S0：多锚点命中 + 可对齐区间延展。广告区间由像素实测决定，不再用模板 Duration 当长度
			// （否则「模板被正片污染」时会把 713 帧当成广告长度，详见 verify/s0/report-s0.md）。
			set, err := BuildMultiAnchorSet(&site.AdTemplates[ti], rangeMultiAnchorParams)
			if err != nil {
				continue
			}
			mSpan := StartSpan("DetectMultiAnchor", "from", segs[blk.Start].Idx, "tpl", site.AdTemplates[ti].ID,
				"frames", media.FrameCount, "anchors", len(set.Anchors), "dense", len(set.Dense))
			h := DetectMultiAnchor(set, media.Frames, media.FrameCount, media.FPS)
			mSpan.End("hit", h.Hit, "start", h.StartFrame, "end", h.EndFrame, "score", h.Score,
				"votes", h.Votes, "origin", h.Origin)
			if h.Hit && h.EndFrame > h.StartFrame {
				// 用「模板全集」把边界按内容延伸到素材真正结束的地方：
				// 模板只是素材的一个片段版本，同一广告在别片里可能更长/更短（实测 11s 模板 ↔ 12.4s 素材）。
				// 只在多锚点已确认命中的情况下延伸，不会把正片当广告。
				extStart, extEnd, extended := libraryExtendFromHit(&site.AdTemplates[ti], media.Frames,
					media.FrameCount, media.FPS, h.StartFrame, h.EndFrame, 0)
				if extended {
					mSpan.Attr("lib_extend", true).Attr("lib_start", extStart).Attr("lib_end", extEnd)
				}
				hits = append(hits, adHit{tpl: ti, start: extStart, end: extEnd, score: h.Score})
			}
		}
		if len(hits) == 0 {
			spanBlk.End("hit", false)
			continue
		}
		sort.SliceStable(hits, func(i, j int) bool { return hits[i].score < hits[j].score })
		accepted := make([]adHit, 0, len(hits))
		for _, h := range hits {
			overlap := false
			for _, a := range accepted {
				if h.start < a.end && a.start < h.end {
					overlap = true
					break
				}
			}
			if !overlap {
				accepted = append(accepted, h)
			}
		}

		// 站点选了「命中即整块删除」：适用于广告和正片烤在同一段、素材又逐片轮换的源站。
		// 只裁广告区间时，模板没覆盖到的那截广告会留下；整块删则保证看不到广告（代价：块内正片一起没了）。
		if strings.EqualFold(strings.TrimSpace(site.RangeBlockPolicy), "drop") {
			drop := make([]int, 0, blk.End-blk.Start+1)
			for i := blk.Start; i <= blk.End && i < len(segs); i++ {
				drop = append(drop, segs[i].Idx)
				res.RangeHits = append(res.RangeHits, SegmentRange{Index: segs[i].Idx, Kind: MarkAd})
			}
			res.Drops = append(res.Drops, drop...)
			res.BlockSegments = append(res.BlockSegments, drop...)
			for _, a := range accepted {
				res.TemplateIDs = append(res.TemplateIDs, site.AdTemplates[a.tpl].ID)
			}
			spanBlk.End("hit", true, "policy", "drop", "segs", len(drop))
			continue
		}

		// 逐段求「保留子区间」：整段减去所有命中区间。只有保留段是「单一前缀」或「单一后缀」时
		// 才能落成现有媒体端点的裁剪；出现多段保留（广告夹在正片中间）就保守整段丢弃，并记录原因。
		matchedSegs := make([]int, 0, blk.End-blk.Start+1)
		segFrameStart := 0
		for j, n := range media.SegFrames {
			segStart := segFrameStart
			segEnd := segFrameStart + n
			segFrameStart = segEnd
			// 该段内的广告区间（按段内帧号），以及保留子区间
			var adsInSeg []SegmentRange
			var keep [][2]int
			cursor := segStart
			for _, a := range accepted {
				ls := maxInt(a.start, segStart)
				le := minInt(a.end, segEnd)
				if le <= ls {
					continue
				}
				adsInSeg = append(adsInSeg, SegmentRange{
					Index: segs[blk.Start+j].Idx, Start: round3(float64(ls-segStart) / media.FPS),
					End: round3(float64(le-segStart) / media.FPS), Kind: MarkAd,
				})
				if ls > cursor {
					keep = append(keep, [2]int{cursor, ls})
				}
				cursor = maxInt(cursor, le)
			}
			if len(adsInSeg) == 0 {
				continue
			}
			if cursor < segEnd {
				keep = append(keep, [2]int{cursor, segEnd})
			}
			// 允许把「≤2 帧的碎片」并入广告：模板边界本来就有 ±1~2 帧误差，
			// 若因为段首/段尾留了 1 帧正片就判成「广告夹在中间」，会白白整段丢弃几十秒。
			const minSliverFrames = 2
			if len(keep) >= 2 && keep[0][0] == segStart && keep[0][1]-keep[0][0] <= minSliverFrames {
				keep = keep[1:]
			}
			if len(keep) >= 2 && keep[len(keep)-1][1] == segEnd &&
				keep[len(keep)-1][1]-keep[len(keep)-1][0] <= minSliverFrames {
				keep = keep[:len(keep)-1]
			}
			sg := segs[blk.Start+j]
			matchedSegs = append(matchedSegs, sg.Idx)
			res.RangeHits = append(res.RangeHits, adsInSeg...)
			switch {
			case len(keep) == 0:
				res.Drops = append(res.Drops, sg.Idx)
			case len(keep) == 1:
				// 只剩一段正片：无论它在段首、段尾还是**中间**（广告占了两头），都能落成
				// [start_frame,end_frame) 的裁剪——SegmentTrim 本来就支持任意子区间。
				res.Trims[sg.Idx] = newSegmentTrim(sg.Idx, segmentURL(base, sg.Name),
					keep[0][0]-segStart, keep[0][1]-segStart, n, media.FPS)
			default:
				// 段内出现两段以上的正片（广告夹在中间）：当前媒体端点只支持删前缀/删尾部，
				// 保守整段丢弃，避免留下广告；原因写进审计，便于后续改用多区间裁剪。
				res.Errors = append(res.Errors, fmt.Sprintf(
					"第 %d 段广告夹在正片中间（保留 %d 段），保守整段丢弃", sg.Idx, len(keep)))
				res.Drops = append(res.Drops, sg.Idx)
			}
		}
		for _, idx := range matchedSegs {
			res.BlockSegments = append(res.BlockSegments, idx)
		}
		for _, a := range accepted {
			if len(matchedSegs) > 0 {
				res.TemplateIDs = append(res.TemplateIDs, site.AdTemplates[a.tpl].ID)
			}
		}
		spanBlk.End("hit", true, "hits", len(accepted), "matched", len(matchedSegs))
	}
}

func newSegmentTrim(idx int, sourceURL string, startFrame, endFrame, totalFrames int, fps float64) SegmentTrim {
	dur := float64(endFrame-startFrame)/fps + 1024.0/44100.0
	return SegmentTrim{
		Index: idx, SourceURL: sourceURL, StartFrame: startFrame, EndFrame: endFrame,
		TotalFrame: totalFrames, FPS: fps, Duration: round6(dur),
	}
}

func segmentURL(base, name string) string {
	name = strings.TrimSpace(name)
	if httpRe.MatchString(name) {
		return name
	}
	return AbsFromDir(base, name)
}

func fetchTSResource(client *http.Client, rawurl, ua string, maxBytes int64) ([]byte, error) {
	if client == nil {
		return nil, fmt.Errorf("无 HTTP client")
	}
	// 传输层错误重试一次：候选块一旦抓取失败，按既有策略会「保守整块丢弃」，
	// 一次瞬时连接重置（并发抓取 + 源站限流时常见）就会白删十几秒正片。
	// 只在「请求根本没拿到响应」时重试，HTTP 4xx/5xx 不重试（那不是抖动）。
	raw, err := fetchTSResourceOnce(client, rawurl, ua, maxBytes)
	if err == nil {
		return raw, nil
	}
	if !isTransientFetchError(err) {
		return nil, err
	}
	return fetchTSResourceOnce(client, rawurl, ua, maxBytes)
}

// isTransientFetchError 判断错误是否值得重试一次（只针对没有拿到 HTTP 响应的传输错误）。
func isTransientFetchError(err error) bool {
	if err == nil {
		return false
	}
	var statusErr *tsStatusError
	if errors.As(err, &statusErr) {
		return false
	}
	// 已经不是 HTTP 状态错误的都视为传输层问题：连接被重置、超时、EOF、DNS 抖动等。
	return true
}

// tsStatusError 表示「拿到了响应但状态码不对」，这类不重试。
type tsStatusError struct{ code int }

func (e *tsStatusError) Error() string { return fmt.Sprintf("HTTP %d", e.code) }

func fetchTSResourceOnce(client *http.Client, rawurl, ua string, maxBytes int64) ([]byte, error) {
	req, err := http.NewRequest(http.MethodGet, rawurl, nil)
	if err != nil {
		return nil, err
	}
	if ua != "" {
		req.Header.Set("User-Agent", ua)
	}
	if u, err := url.Parse(rawurl); err == nil {
		req.Header.Set("Referer", u.Scheme+"://"+u.Host+"/")
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		return nil, &tsStatusError{code: resp.StatusCode}
	}
	if maxBytes <= 0 {
		maxBytes = 160 << 20
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > maxBytes {
		return nil, fmt.Errorf("TS 超过大小上限 %d", maxBytes)
	}
	if len(b) == 0 {
		return nil, fmt.Errorf("空响应")
	}
	return normalizeTSPrefix(b), nil
}

// normalizeTSPrefix 去掉 TS 负载前面的非 TS 前缀。
//
// 实测 svip 源站的部分片段会把一个 16×16 的 PNG 占位图（77 字节）拼在 MPEG-TS 前面
// （0450.ts 返回 image/png，PNG 结束符后紧跟 0x47 同步字节的 TS 数据）。ffmpeg 会把它当
// PNG 图片解码（0 帧），导致该段摘取/解码失败、整块判不出来。这里找连续 4 个 188 字节
// 间隔的 0x47 同步字节作为 TS 起点并切掉前缀；本来就是 TS（首字节 0x47）的负载原样返回。
func normalizeTSPrefix(raw []byte) []byte {
	if len(raw) < 188*2 || raw[0] == 0x47 {
		return raw
	}
	limit := len(raw) - 188*3
	if limit > 4096 {
		limit = 4096
	}
	for o := 1; o < limit; o++ {
		if raw[o] == 0x47 && raw[o+188] == 0x47 && raw[o+376] == 0x47 && raw[o+564] == 0x47 {
			return raw[o:]
		}
	}
	return raw
}

// FetchTSBytes 供 web 层做切点分析时抓取完整 TS（与段内检测共用 UA/Referer/上限逻辑）。
func FetchTSBytes(client *http.Client, rawurl, ua string, maxBytes int64) ([]byte, error) {
	return fetchTSResource(client, rawurl, ua, maxBytes)
}

func extractVideoFrames(raw []byte) ([]byte, int, float64, error) {
	tmp, err := os.CreateTemp("", "qcb-range-src-*.ts")
	if err != nil {
		return nil, 0, 0, err
	}
	name := tmp.Name()
	if _, err = tmp.Write(raw); err == nil {
		err = tmp.Close()
	} else {
		_ = tmp.Close()
	}
	if err != nil {
		_ = os.Remove(name)
		return nil, 0, 0, err
	}
	defer os.Remove(name)
	return extractVideoFramesFile(name)
}

func extractVideoFramesFile(path string) ([]byte, int, float64, error) {
	ctx, cancel := context.WithTimeout(context.Background(), defaultTemplateTimeout())
	defer cancel()
	probeSpan := StartSpan("decoder.ffprobe_fps", "file_bytes", traceFileSize(path))
	probeCmd, err := mediaCommand(ctx, "ffprobe", "-v", "error", "-select_streams", "v:0",
		"-show_entries", "stream=avg_frame_rate,r_frame_rate", "-of", "json", path)
	if err != nil {
		probeSpan.End("err", err.Error())
		return nil, 0, 0, err
	}
	fpsOut, err := probeCmd.Output()
	if err != nil {
		probeSpan.End("err", "ffprobe_failed")
		return nil, 0, 0, fmt.Errorf("ffprobe 不可用或输入异常: %v", err)
	}
	var info struct {
		Streams []struct {
			Avg string `json:"avg_frame_rate"`
			R   string `json:"r_frame_rate"`
		} `json:"streams"`
	}
	if json.Unmarshal(fpsOut, &info) != nil || len(info.Streams) == 0 {
		return nil, 0, 0, fmt.Errorf("ffprobe 未返回视频流")
	}
	fps, _ := strconv.ParseFloat(info.Streams[0].Avg, 64)
	if fps <= 0 {
		fps = parseRational(info.Streams[0].Avg)
	}
	if fps <= 0 {
		fps = parseRational(info.Streams[0].R)
	}
	if fps <= 0 {
		probeSpan.End("err", "no_fps")
		return nil, 0, 0, fmt.Errorf("无法确定帧率")
	}
	probeSpan.End("fps", fps)
	// 等比缩放后居中补黑边：同一广告素材可能以 2:1、16:9 等不同画幅封装；
	// 直接拉伸会把同一个画面学成两个完全不同的缩略图，跨画幅复用会失效。
	vf := fmt.Sprintf("scale=%d:%d:force_original_aspect_ratio=decrease,pad=%d:%d:(ow-iw)/2:(oh-ih)/2:color=black,format=gray",
		templateThumbW, templateThumbH, templateThumbW, templateThumbH)
	ffmpegPath, err := mediaExecPath("ffmpeg")
	if err != nil {
		return nil, 0, 0, err
	}
	args := []string{"-hide_banner", "-v", "error", "-i", path,
		"-map", "0:v:0", "-an", "-vf", vf}
	args = append(args, videoFPSArgs(ffmpegPath)...)
	args = append(args, "-f", "rawvideo", "pipe:1")
	cmd := exec.CommandContext(ctx, ffmpegPath, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	decodeSpan := StartSpan("decoder.ffmpeg_frames", "fps", fps, "vf", vf)
	frames, err := cmd.Output()
	decodeSpan.End("out_bytes", len(frames), "frames", len(frames)/(templateThumbW*templateThumbH), "err", errStr(err))
	if err != nil {
		return nil, 0, 0, fmt.Errorf("ffmpeg 提取缩略帧失败: %v %s", err, strings.TrimSpace(stderr.String()))
	}
	n := templateThumbW * templateThumbH
	if len(frames) == 0 || len(frames)%n != 0 {
		return nil, 0, 0, fmt.Errorf("缩略帧输出长度异常: %d", len(frames))
	}
	return frames, len(frames) / n, fps, nil
}

func parseRational(s string) float64 {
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

// BuildTemplatesFromRanges 把人工段内广告区间拼成连续广告片，生成低分辨率特征模板。
// 跨段相邻的区间（前一段标记到尾部、后一段从头部开始）会拼成同一个模板。
func BuildTemplatesFromRanges(client *http.Client, ua string, ranges []LearnRange, timeout time.Duration) ([]AdTemplate, []string) {
	if client == nil {
		return nil, []string{"HTTP client 不可用"}
	}
	_ = timeout
	groups := groupLearnRanges(ranges)
	out := []AdTemplate{}
	failures := []string{}
	seen := map[string]bool{}
	for _, grp := range groups {
		tpl, err := buildTemplateFromGroup(client, ua, grp)
		if err != nil {
			failures = append(failures, fmt.Sprintf("%d-%d: %v", grp[0].Index, grp[len(grp)-1].Index, err))
			continue
		}
		if tpl == nil || seen[tpl.ID] {
			continue
		}
		seen[tpl.ID] = true
		out = append(out, *tpl)
	}
	return out, failures
}

func groupLearnRanges(ranges []LearnRange) [][]LearnRange {
	valid := make([]LearnRange, 0, len(ranges))
	for _, r := range ranges {
		if r.Kind != "" && r.Kind != MarkAd {
			continue
		}
		if r.Index <= 0 || r.URL == "" || !(r.End > r.Start) {
			continue
		}
		valid = append(valid, r)
	}
	sort.Slice(valid, func(i, j int) bool {
		if valid[i].Index != valid[j].Index {
			return valid[i].Index < valid[j].Index
		}
		return valid[i].Start < valid[j].Start
	})
	// 同一段内重叠/相邻的标记先合并。
	merged := make([]LearnRange, 0, len(valid))
	for _, r := range valid {
		if len(merged) > 0 {
			last := &merged[len(merged)-1]
			if last.Index == r.Index && r.Start <= last.End+0.10 {
				if r.End > last.End {
					last.End = r.End
				}
				continue
			}
		}
		merged = append(merged, r)
	}
	groups := [][]LearnRange{}
	for _, r := range merged {
		if len(groups) > 0 {
			g := groups[len(groups)-1]
			last := g[len(g)-1]
			nearEnd := last.Dur > 0 && last.End >= last.Dur-0.15
			if r.Index == last.Index+1 && nearEnd && r.Start <= 0.15 {
				groups[len(groups)-1] = append(g, r)
				continue
			}
		}
		groups = append(groups, []LearnRange{r})
	}
	return groups
}

func buildTemplateFromGroup(client *http.Client, ua string, grp []LearnRange) (*AdTemplate, error) {
	frames := []byte{}
	totalFrames := 0
	fps := 0.0
	n := templateThumbW * templateThumbH
	cache := map[string][]byte{}
	cntCache := map[string]int{}
	for _, r := range grp {
		fr, ok := cache[r.URL]
		cnt := cntCache[r.URL]
		if !ok {
			raw, err := fetchTSResource(client, r.URL, ua, 160<<20)
			if err != nil {
				return nil, fmt.Errorf("第 %d 段抓取失败: %w", r.Index, err)
			}
			f, c, fsp, err := extractVideoFrames(raw)
			if err != nil {
				return nil, fmt.Errorf("第 %d 段解码失败: %w", r.Index, err)
			}
			if fps == 0 {
				fps = fsp
			} else if math.Abs(fps-fsp) > 0.01 {
				return nil, fmt.Errorf("标记区间内帧率不一致")
			}
			fr, cnt = f, c
			cache[r.URL], cntCache[r.URL] = fr, cnt
		}
		start := int(math.Round(r.Start * fps))
		end := int(math.Round(r.End * fps))
		start = clampInt(start, 0, cnt)
		end = clampInt(end, 0, cnt)
		if end <= start {
			continue
		}
		frames = append(frames, fr[start*n:end*n]...)
		totalFrames += end - start
	}
	if totalFrames < templateSampleStep || fps <= 0 {
		return nil, fmt.Errorf("有效标记帧不足")
	}
	samples := make([]TemplateSample, 0, (totalFrames+templateSampleStep-1)/templateSampleStep)
	dense := make([]TemplateSample, 0, totalFrames)
	h := sha256.New()
	for i := 0; i < totalFrames; i += templateSampleStep {
		thumb := append([]byte(nil), frames[i*n:(i+1)*n]...)
		samples = append(samples, TemplateSample{Time: float64(i) / fps, Thumb: thumb})
		h.Write(thumb)
	}
	// 逐帧密帧只服务延展阶段（边界精度到 1 帧）。命中阶段仍用上面的稀疏样本，成本不变。
	for i := 0; i < totalFrames; i++ {
		dense = append(dense, TemplateSample{Time: float64(i) / fps,
			Thumb: append([]byte(nil), frames[i*n:(i+1)*n]...)})
	}
	id := "tpl_" + hex.EncodeToString(h.Sum(nil)[:8])
	return &AdTemplate{
		ID: id, Version: 1, Width: templateThumbW, Height: templateThumbH,
		FrameCount: totalFrames, FPS: fps, Duration: round6(float64(totalFrames) / fps),
		SampleEvery: float64(templateSampleStep) / fps, Samples: samples,
		Dense:     dense,
		FrameDiff: 0, CreatedAt: time.Now().Format(time.RFC3339),
	}, nil
}

func uniqueInts(in []int) []int {
	if len(in) == 0 {
		return nil
	}
	sort.Ints(in)
	out := in[:1]
	for _, v := range in[1:] {
		if v != out[len(out)-1] {
			out = append(out, v)
		}
	}
	return out
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func round3(v float64) float64 { return math.Round(v*1000) / 1000 }
func round6(v float64) float64 { return math.Round(v*1000000) / 1000000 }

// TempPath 给测试/调试使用；生产缓存路径由 MaterializeSegmentTrim 决定。
func TempPath(dir, pattern string) string {
	return filepath.Join(dir, pattern)
}

package core

import (
	"fmt"
	"math"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
)

// 块级码率闸门（默认关闭）。
//
// 语义：对一个候选块（shortDiscBlocks 产出的 DISC 短块），先用 HEAD 取
// Content-Length 估出「块码率」，低于 k×本片正片码率中位时整块跳过——
// 不抓取、不解码、不参与模板匹配。它只决定「要不要解码这块」，
// 不改变任何段的最终判定（命中仍然只来自真正解码过的块）。
//
// 默认关闭，且关闭时不发起任何请求、不写任何新字段（行为与原逻辑一致）：
//   - 站点配置 range_gate_k ∈ [0.4,0.8] 才启用；
//   - QCB_RANGE_GATE=off 是全局回滚开关（无视站点配置）；
//   - QCB_RANGE_GATE_K 只给基准/测试用（站点未配置时生效）。
//
// 为什么上限是 0.8：第三片（v13.wsyzym3u8.com，广告 157-164）的广告块码率
// 2092kbps / 正片中位 1658kbps = 1.26；k=1.0 时 9 段采样估中位的误差 P90=21%，
// 实测 2000 次抽样有 2.7% 会把阈值抬过广告块 → 广告被跳过、原样播出。
// k=0.8 时三次抽样实验（m=5/9/15）的误跳概率都是 0。
const (
	// RangeGateKMin/RangeGateKMax 是配置允许的区间。
	RangeGateKMin = 0.4
	RangeGateKMax = 0.8
	// rangeGateRefSamples 估本片正片码率中位的采样段数（按段序号均匀取）。
	rangeGateRefSamples = 9
	// rangeGateProbeSegs 每个候选块只探前 N 段的 Content-Length（0=整块）。
	// N=1 时块级跳过决定与整块真值的吻合度：A 3/3、B 44/57(77%)、F3 53/64(83%)。
	rangeGateProbeSegs = 1
	// rangeGateProbeWorkers 参考码率采样的并发度（串行 9 次 HEAD 实测 7-9s）。
	rangeGateProbeWorkers = 4
)

// BlockGateSkip 一条「块被闸门跳过」的审计记录，写进 scans/*.json 的 gate_skips。
type BlockGateSkip struct {
	From  int     `json:"from"` // 块首段号（1-based，含）
	To    int     `json:"to"`   // 块尾段号（1-based，含）
	Segs  int     `json:"segs"` // 块内段数
	Dur   float64 `json:"dur"`  // 块时长（秒）
	KBPS  float64 `json:"kbps"` // 探测得到的块码率（探测段前缀）
	Ref   float64 `json:"ref"`  // 本片正片码率中位估计
	K     float64 `json:"k"`    // 生效系数
	Probe int     `json:"probe_segs"`
}

// RangeGateInfo 一次扫描的闸门摘要（关闭时不写）。
type RangeGateInfo struct {
	K            float64 `json:"k"`
	RefKBPS      float64 `json:"ref_kbps"`
	RefSegs      int     `json:"ref_segs"`
	ProbeSegs    int     `json:"probe_segs"`
	Blocks       int     `json:"blocks"`
	Skipped      int     `json:"blocks_skipped"`
	SkippedSec   float64 `json:"sec_skipped"`
	SkippedBytes int64   `json:"bytes_skipped"`
	Failed       string  `json:"failed,omitempty"` // 非空 = 闸门 fail-open 的原因
}

// rangeGatePlan 一次 detectRangeAds 的闸门计划；nil 表示闸门关闭。
type rangeGatePlan struct {
	k, ref float64
	probe  int
	skips  map[rangeBlock]*BlockGateSkip
	info   *RangeGateInfo
}

// skip 判断某个块是否被跳过；nil plan 永远返回不跳过（关闭路径）。
func (g *rangeGatePlan) skip(b rangeBlock) (*BlockGateSkip, bool) {
	if g == nil || len(g.skips) == 0 {
		return nil, false
	}
	s, ok := g.skips[b]
	return s, ok
}

// pendingBlocks 去掉被闸门跳过的块，返回真正要抓取+解码的块（保持原顺序）。
// 关闭时原样返回入参切片，不分配新内存。
func (g *rangeGatePlan) pendingBlocks(blocks []rangeBlock) []rangeBlock {
	if g == nil || len(g.skips) == 0 {
		return blocks
	}
	out := make([]rangeBlock, 0, len(blocks)-len(g.skips))
	for _, blk := range blocks {
		if _, ok := g.skips[blk]; ok {
			continue
		}
		out = append(out, blk)
	}
	return out
}

// siteRangeGateK 返回本次扫描的闸门系数；0 = 关闭。
func siteRangeGateK(site *Site) float64 {
	if strings.EqualFold(strings.TrimSpace(os.Getenv("QCB_RANGE_GATE")), "off") {
		return 0
	}
	k := 0.0
	if site != nil {
		k = site.RangeGateK
	}
	if k == 0 {
		if v, err := strconv.ParseFloat(strings.TrimSpace(os.Getenv("QCB_RANGE_GATE_K")), 64); err == nil {
			k = v
		}
	}
	if math.IsNaN(k) || math.IsInf(k, 0) || k < RangeGateKMin || k > RangeGateKMax {
		return 0
	}
	return k
}

// headSegmentBytes 只取一个段的 Content-Length（不下载正文）。
// 源站不支持 HEAD、返回 chunked（-1）、非 200/206、或长度非正都算失败。
func (p *Parser) headSegmentBytes(rawurl string) (int64, error) {
	if p == nil || p.Client == nil {
		return 0, fmt.Errorf("无 HTTP client")
	}
	req, err := http.NewRequest(http.MethodHead, rawurl, nil)
	if err != nil {
		return 0, err
	}
	if p.UA != "" {
		req.Header.Set("User-Agent", p.UA)
	}
	if u, err := url.Parse(rawurl); err == nil {
		req.Header.Set("Referer", u.Scheme+"://"+u.Host+"/")
	}
	resp, err := p.Client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		return 0, fmt.Errorf("HEAD HTTP %d", resp.StatusCode)
	}
	if resp.ContentLength <= 0 {
		return 0, fmt.Errorf("HEAD 未给出 Content-Length")
	}
	return resp.ContentLength, nil
}

// rangeGateRefKBPS 估本片正片码率中位：按段序号均匀取 rangeGateRefSamples 段，
// HEAD 取 Content-Length，kbps = bytes*8/dur，取中位。任一段失败即整体失败
// （fail-open：闸门不生效，按原逻辑解码），避免阈值估错导致广告被跳。
func (p *Parser) rangeGateRefKBPS(segs []Segment, base string) (float64, int, error) {
	if len(segs) == 0 {
		return 0, 0, fmt.Errorf("没有段")
	}
	n := rangeGateRefSamples
	if n > len(segs) {
		n = len(segs)
	}
	picks := make([]int, 0, n)
	for j := 0; j < n; j++ {
		i := j * len(segs) / n
		if len(picks) > 0 && picks[len(picks)-1] == i {
			continue
		}
		picks = append(picks, i)
	}
	kbps := make([]float64, len(picks))
	errs := make([]error, len(picks))
	sem := make(chan struct{}, rangeGateProbeWorkers)
	var wg sync.WaitGroup
	for j := range picks {
		i := picks[j]
		s := segs[i]
		if s.Dur <= 0 {
			errs[j] = fmt.Errorf("第 %d 段时长为 0", s.Idx)
			continue
		}
		wg.Add(1)
		go func(j, i int, s Segment) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			sp := StartSpan("range.gate.probe", "seg", s.Idx, "dur", s.Dur, "kind", "ref")
			b, err := p.headSegmentBytes(segmentURL(base, s.Name))
			if err != nil {
				sp.End("err", errStr(err))
				errs[j] = err
				return
			}
			sp.End("bytes", b, "kbps", round3(float64(b)*8/s.Dur))
			kbps[j] = float64(b) * 8 / s.Dur
		}(j, i, s)
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return 0, 0, err
		}
	}
	sort.Float64s(kbps)
	ref := kbps[len(kbps)/2]
	if len(kbps)%2 == 0 {
		ref = (kbps[len(kbps)/2-1] + kbps[len(kbps)/2]) / 2
	}
	return ref, len(kbps), nil
}

// rangeGateBlockKBPS 用块内前 maxSegs 段的 Content-Length 估块码率。
// maxSegs<=0 表示整块；返回 (kbps, 探测字节, 探测段数)。
func (p *Parser) rangeGateBlockKBPS(segs []Segment, blk rangeBlock, base string, maxSegs int) (float64, int64, int, error) {
	n := blk.End - blk.Start + 1
	m := maxSegs
	if m <= 0 || m > n {
		m = n
	}
	var bytes int64
	var dur float64
	for j := 0; j < m; j++ {
		s := segs[blk.Start+j]
		if s.Dur <= 0 {
			return 0, 0, 0, fmt.Errorf("第 %d 段时长为 0", s.Idx)
		}
		sp := StartSpan("range.gate.probe", "seg", s.Idx, "dur", s.Dur, "kind", "block")
		b, err := p.headSegmentBytes(segmentURL(base, s.Name))
		if err != nil {
			sp.End("err", errStr(err))
			return 0, 0, 0, err
		}
		sp.End("bytes", b, "kbps", round3(float64(b)*8/s.Dur))
		bytes += b
		dur += s.Dur
	}
	if dur <= 0 {
		return 0, 0, 0, fmt.Errorf("块时长为 0")
	}
	return float64(bytes) * 8 / dur, bytes, m, nil
}

// planRangeGate 为一次 detectRangeAds 生成闸门计划；返回 nil 表示关闭。
// 估算失败时返回带 Failed 的计划（fail-open：skips 为空，所有块照旧解码）。
func (p *Parser) planRangeGate(segs []Segment, blocks []rangeBlock, base string, site *Site) *rangeGatePlan {
	k := siteRangeGateK(site)
	if k == 0 || len(blocks) == 0 {
		return nil
	}
	span := StartSpan("range.gate", "k", k, "blocks", len(blocks), "probe_segs", rangeGateProbeSegs)
	plan := &rangeGatePlan{
		k: k, probe: rangeGateProbeSegs, skips: map[rangeBlock]*BlockGateSkip{},
		info: &RangeGateInfo{K: k, ProbeSegs: rangeGateProbeSegs, Blocks: len(blocks)},
	}
	ref, refSegs, err := p.rangeGateRefKBPS(segs, base)
	if err != nil {
		plan.info.Failed = "参考码率估计失败: " + errStr(err)
		span.End("failed", plan.info.Failed)
		return plan
	}
	plan.ref = ref
	plan.info.RefKBPS = round3(ref)
	plan.info.RefSegs = refSegs
	thr := k * ref
	for _, blk := range blocks {
		kb, bytes, probe, err := p.rangeGateBlockKBPS(segs, blk, base, plan.probe)
		if err != nil {
			// 单块探测失败：只放弃这一块的跳过，其余块照旧（fail-open 到解码）。
			continue
		}
		if kb < thr {
			sk := &BlockGateSkip{
				From: segs[blk.Start].Idx, To: segs[blk.End].Idx, Segs: blk.End - blk.Start + 1,
				Dur: round3(blockDur(segs, blk)), KBPS: round3(kb), Ref: round3(ref), K: k, Probe: probe,
			}
			plan.skips[blk] = sk
			plan.info.Skipped++
			plan.info.SkippedSec += sk.Dur
			plan.info.SkippedBytes += bytes
			// 与真正解码过的块共用 range.block 这个 span 名，另带 gate_skip=true：
			// trace 里一眼能看出「这块没解码是因为码率闸门」，而不是解码失败。
			sp := StartSpan("range.block", "from", sk.From, "to", sk.To, "segs", sk.Segs)
			sp.End("gate_skip", true, "kbps", sk.KBPS, "ref", sk.Ref, "k", k)
		}
	}
	plan.info.SkippedSec = round3(plan.info.SkippedSec)
	span.End("ref_kbps", plan.info.RefKBPS, "skipped", plan.info.Skipped,
		"sec_skipped", plan.info.SkippedSec, "failed", plan.info.Failed)
	return plan
}

// blockDur 返回块的秒数和。
func blockDur(segs []Segment, blk rangeBlock) float64 {
	d := 0.0
	for i := blk.Start; i <= blk.End; i++ {
		d += segs[i].Dur
	}
	return d
}

package core

// range_prefilter.go：大量短 DISCONTINUITY 块时的快速候选预筛。
//
// 背景：部分源站把每 ~20s 都切成一个 DISCONTINUITY 块，整部片有 120 个短块。
// 旧逻辑会对 120 个块全部下载并 ffmpeg 解码，后台测试解析要等几分钟；而实际广告
// 素材在同一片里会重复出现（同一广告位多次，或同一创意复投）。
//
// 做法：只对每块的 TS 发 HTTP HEAD，用 ETag/Last-Modified + Content-Length 分组；
// 在多个不同块中重复出现的块才进入昂贵的像素模板匹配。先采样每块首段；找不到重复
// 再补采中点/末段；仍找不到就返回 false，由调用方走原有全量扫描，保证正确性兜底。
//
// 预筛只会缩小候选集，不产生任何删除/裁剪决定；最终命中仍由真实解码帧与模板决定。

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	rangePrefilterMinBlocks   = 16
	rangePrefilterHeadWorkers = 24
	rangePrefilterHeadTimeout = 3 * time.Second
	// previewScanMaxBytes 是「同步预览愿意当场下载的字节上限」。
	// 实测 xgplay17 一条片只有 2 个候选块、却要下 20–38MB（源站 ~0.7MB/s → 一分钟），
	// 这种规模的扫描改成后台做，页面先返回「后台识别中」，不再让用户对着转圈等一分钟。
	previewScanMaxBytes = 12 << 20
)

// RangePrefilterInfo 是写入扫描记录与 trace 的预筛审计摘要。
type RangePrefilterInfo struct {
	Mode            string `json:"mode"`
	Stage           string `json:"stage"`
	TotalBlocks     int    `json:"total_blocks"`
	CandidateBlocks int    `json:"candidate_blocks"`
	ScannedBlocks   int    `json:"scanned_blocks,omitempty"`
	SampledSegments int    `json:"sampled_segments"`
	DuplicateGroups int    `json:"duplicate_groups"`
}

type rangePrefilterPlan struct {
	candidates []rangeBlock
	info       *RangePrefilterInfo
}

const (
	rangeDurationTolRatio = 0.03 // 时长预筛容差 = max(0.4s, 广告时长 × 3%)
	rangeDurationMaxCand  = 12   // 时长预筛候选组上限：再多就不值得解码，退回后台全量扫描
)

// planRangeDurationPrefilter 只靠播放列表时长找出「可能装着这支广告」的候选组。
// 广告区间可能落在一个块内，也可能横跨两个相邻块（片源把广告切成 13s+7s 两个 DISCONTINUITY）。
// 它不下载任何 TS，成本≈0；命中后仍由真实解码 + 模板比对决定，因此只是候选缩小，不是判定。
func planRangeDurationPrefilter(segs []Segment, blocks []rangeBlock, site *Site) (*rangePrefilterPlan, bool) {
	if len(blocks) == 0 || site == nil || len(site.AdTemplates) == 0 {
		return nil, false
	}
	durOf := func(b rangeBlock) float64 {
		d := 0.0
		for i := b.Start; i <= b.End && i < len(segs); i++ {
			d += segs[i].Dur
		}
		return d
	}
	set := map[int]bool{}
	groups := 0
	for _, tpl := range site.AdTemplates {
		adDur := tpl.Duration
		if adDur <= 0 && tpl.FPS > 0 {
			adDur = float64(tpl.FrameCount) / tpl.FPS
		}
		if adDur <= 0 {
			continue
		}
		tol := adDur * rangeDurationTolRatio
		if tol < 0.4 {
			tol = 0.4
		}
		for i, b := range blocks {
			if math.Abs(durOf(b)-adDur) <= tol {
				set[i] = true
				groups++
			}
			if i+1 < len(blocks) && math.Abs(durOf(b)+durOf(blocks[i+1])-adDur) <= tol {
				set[i] = true
				set[i+1] = true
				groups++
			}
		}
	}
	if len(set) == 0 || len(set) > rangeDurationMaxCand {
		return nil, false
	}
	idxs := make([]int, 0, len(set))
	for i := range set {
		idxs = append(idxs, i)
	}
	sort.Ints(idxs)
	out := make([]rangeBlock, 0, len(idxs))
	for _, i := range idxs {
		out = append(out, blocks[i])
	}
	return &rangePrefilterPlan{candidates: out, info: &RangePrefilterInfo{
		Mode: "duration", Stage: "playlist", TotalBlocks: len(blocks),
		CandidateBlocks: len(out), DuplicateGroups: groups,
	}}, true
}

// planRangePrefilter 用 HEAD 内容签名找出「在多个不同块中重复出现」的候选块。
// 返回 false 表示没有足够可靠的重复候选，调用方必须走全量扫描。
func (p *Parser) planRangePrefilter(segs []Segment, blocks []rangeBlock, base string, site *Site) (*rangePrefilterPlan, bool) {
	if p == nil || p.Client == nil || len(blocks) < rangePrefilterMinBlocks {
		return nil, false
	}
	posBlock := make(map[int]int, len(segs))
	for bi, b := range blocks {
		for pos := b.Start; pos <= b.End && pos < len(segs); pos++ {
			posBlock[pos] = bi
		}
	}
	sigByPos := map[int]string{}
	sampled := map[int]bool{}
	stages := []struct {
		name string
		pos  func(rangeBlock) []int
	}{
		{"first", func(b rangeBlock) []int { return []int{b.Start} }},
		{"first+mid+last", func(b rangeBlock) []int {
			if b.End <= b.Start {
				return nil
			}
			return []int{(b.Start + b.End) / 2, b.End}
		}},
	}
	for _, stage := range stages {
		idxs := make([]int, 0, len(blocks)*2)
		for _, b := range blocks {
			for _, pos := range stage.pos(b) {
				if pos < b.Start || pos > b.End || sampled[pos] {
					continue
				}
				sampled[pos] = true
				idxs = append(idxs, pos)
			}
		}
		sigs, ok := p.probeRangeHeadSignatures(segs, base, idxs)
		if !ok {
			break
		}
		for pos, sig := range sigs {
			sigByPos[pos] = sig
		}
		cands, groups := duplicateCandidateBlocks(sigByPos, posBlock, blocks)
		if len(cands) > 0 {
			return &rangePrefilterPlan{
				candidates: cands,
				info: &RangePrefilterInfo{
					Mode: "duplicate-head", Stage: stage.name,
					TotalBlocks: len(blocks), CandidateBlocks: len(cands),
					SampledSegments: len(sigByPos), DuplicateGroups: groups,
				},
			}, true
		}
	}
	return nil, false
}

func (p *Parser) probeRangeHeadSignatures(segs []Segment, base string, idxs []int) (map[int]string, bool) {
	if len(idxs) == 0 {
		return nil, false
	}
	ctx, cancel := context.WithTimeout(context.Background(), rangePrefilterHeadTimeout)
	defer cancel()
	workers := rangePrefilterHeadWorkers
	if workers > len(idxs) {
		workers = len(idxs)
	}
	jobs := make(chan int)
	sigs := make(map[int]string, len(idxs))
	var mu sync.Mutex
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for pos := range jobs {
				if ctx.Err() != nil {
					continue
				}
				sig, ok := p.headSegmentSignature(ctx, segs[pos], base)
				if !ok {
					// 源站不支持 HEAD 或不返回校验头：退到「Range 取前 64KB 算哈希」。
					sig, ok = p.segmentContentSignature(ctx, segs[pos], base)
				}
				if !ok {
					continue
				}
				mu.Lock()
				sigs[pos] = sig
				mu.Unlock()
			}
		}()
	}
sendLoop:
	for _, pos := range idxs {
		select {
		case jobs <- pos:
		case <-ctx.Done():
			break sendLoop
		}
	}
	close(jobs)
	wg.Wait()
	if ctx.Err() != nil {
		return sigs, false
	}
	// 至少 75% 的采样拿到可比较签名才启用预筛；否则宁可退回全量扫描。
	if len(sigs) == 0 || len(sigs)*4 < len(idxs)*3 {
		return sigs, false
	}
	return sigs, true
}

func (p *Parser) headSegmentSignature(ctx context.Context, seg Segment, base string) (string, bool) {
	rawurl := segmentURL(base, seg.Name)
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, rawurl, nil)
	if err != nil {
		return "", false
	}
	if p.UA != "" {
		req.Header.Set("User-Agent", p.UA)
	}
	if u, err := url.Parse(rawurl); err == nil {
		req.Header.Set("Referer", u.Scheme+"://"+u.Host+"/")
	}
	resp, err := p.Client.Do(req)
	if err != nil {
		return "", false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		return "", false
	}
	length := resp.ContentLength
	if length <= 0 {
		if v := strings.TrimSpace(resp.Header.Get("Content-Length")); v != "" {
			if n, perr := strconv.ParseInt(v, 10, 64); perr == nil {
				length = n
			}
		}
	}
	if length <= 0 {
		return "", false
	}
	// 优先 ETag；没有 ETag 时用 Last-Modified。两者都没有时不猜内容相同。
	if etag := strings.TrimSpace(resp.Header.Get("ETag")); etag != "" {
		return fmt.Sprintf("e|%s|%d", etag, length), true
	}
	if lastMod := strings.TrimSpace(resp.Header.Get("Last-Modified")); lastMod != "" {
		return fmt.Sprintf("m|%s|%d", lastMod, length), true
	}
	return "", false
}

// rangeSigBytes 是「没有 ETag/Last-Modified 时」用来算内容签名的头部字节数。
// 一小段 TS 头部足以区分不同素材（PAT/PMT + 首个 GOP 的 SPS/PPS/IDR 都在最前面），
// 120 个块 × 64KB ≈ 7.7MB，比整片 300MB 低两个数量级。
const rangeSigBytes = 64 << 10

// segmentContentSignature 给「HEAD 拿不到校验头」的源站兜底：用 Range 取前 64KB 算 SHA-256。
// 只读一小段，仍然不下载整段 TS。
func (p *Parser) segmentContentSignature(ctx context.Context, seg Segment, base string) (string, bool) {
	rawurl := segmentURL(base, seg.Name)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawurl, nil)
	if err != nil {
		return "", false
	}
	if p.UA != "" {
		req.Header.Set("User-Agent", p.UA)
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=0-%d", rangeSigBytes-1))
	if u, err := url.Parse(rawurl); err == nil {
		req.Header.Set("Referer", u.Scheme+"://"+u.Host+"/")
	}
	resp, err := p.Client.Do(req)
	if err != nil {
		return "", false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		return "", false
	}
	buf, err := io.ReadAll(io.LimitReader(resp.Body, rangeSigBytes))
	if err != nil || len(buf) == 0 {
		return "", false
	}
	sum := sha256.Sum256(buf)
	return fmt.Sprintf("h|%d|%x", len(buf), sum[:16]), true
}

// estimateRangeScanBytes 用 HEAD 的 Content-Length 估算「扫完所有候选短块要下多少字节」。
// 拿不到长度（源站不支持 HEAD）时返回 0，表示「无法估算」，调用方按原逻辑继续。
func (p *Parser) estimateRangeScanBytes(segs []Segment, blocks []rangeBlock, base string) int64 {
	idxs := make([]int, 0, len(blocks)*4)
	seen := map[int]bool{}
	for _, b := range blocks {
		for pos := b.Start; pos <= b.End && pos < len(segs); pos++ {
			if !seen[pos] {
				seen[pos] = true
				idxs = append(idxs, pos)
			}
		}
	}
	if len(idxs) == 0 {
		return 0
	}
	ctx, cancel := context.WithTimeout(context.Background(), rangePrefilterHeadTimeout)
	defer cancel()
	workers := rangePrefilterHeadWorkers
	if workers > len(idxs) {
		workers = len(idxs)
	}
	jobs := make(chan int)
	var mu sync.Mutex
	var total int64
	got := 0
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for pos := range jobs {
				if ctx.Err() != nil {
					continue
				}
				n, ok := p.headSegmentLength(ctx, segs[pos], base)
				if !ok {
					continue
				}
				mu.Lock()
				total += n
				got++
				mu.Unlock()
			}
		}()
	}
sendLoop:
	for _, pos := range idxs {
		select {
		case jobs <- pos:
		case <-ctx.Done():
			break sendLoop
		}
	}
	close(jobs)
	wg.Wait()
	// 覆盖不到一半就不拿它做决定（否则「部分 0 字节」会误判成小扫描）。
	if got*2 < len(idxs) {
		return 0
	}
	return total
}

func (p *Parser) headSegmentLength(ctx context.Context, seg Segment, base string) (int64, bool) {
	rawurl := segmentURL(base, seg.Name)
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, rawurl, nil)
	if err != nil {
		return 0, false
	}
	if p.UA != "" {
		req.Header.Set("User-Agent", p.UA)
	}
	if u, err := url.Parse(rawurl); err == nil {
		req.Header.Set("Referer", u.Scheme+"://"+u.Host+"/")
	}
	resp, err := p.Client.Do(req)
	if err != nil {
		return 0, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		return 0, false
	}
	if resp.ContentLength > 0 {
		return resp.ContentLength, true
	}
	if v := strings.TrimSpace(resp.Header.Get("Content-Length")); v != "" {
		if n, perr := strconv.ParseInt(v, 10, 64); perr == nil && n > 0 {
			return n, true
		}
	}
	return 0, false
}

func duplicateCandidateBlocks(sigByPos map[int]string, posBlock map[int]int, blocks []rangeBlock) ([]rangeBlock, int) {
	groups := map[string]map[int]bool{}
	for pos, sig := range sigByPos {
		bi, ok := posBlock[pos]
		if !ok {
			continue
		}
		set := groups[sig]
		if set == nil {
			set = map[int]bool{}
			groups[sig] = set
		}
		set[bi] = true
	}
	candidateSet := map[int]bool{}
	dupGroups := 0
	for _, set := range groups {
		if len(set) < 2 {
			continue
		}
		dupGroups++
		for bi := range set {
			candidateSet[bi] = true
		}
	}
	idxs := make([]int, 0, len(candidateSet))
	for bi := range candidateSet {
		idxs = append(idxs, bi)
	}
	sort.Ints(idxs)
	out := make([]rangeBlock, 0, len(idxs))
	for _, bi := range idxs {
		if bi >= 0 && bi < len(blocks) {
			out = append(out, blocks[bi])
		}
	}
	return out, dupGroups
}

// collapseEquivalentBlocks 对候选块做逐段内容签名比较：签名序列完全相同的块只保留第一个做像素匹配，
// 其余等价块在结果出来后按段号一一复制。它只减少重复下载/解码，不改变被验证过的内容范围。
func (p *Parser) collapseEquivalentBlocks(segs []Segment, blocks []rangeBlock, base string) ([]rangeBlock, map[rangeBlock][]rangeBlock, bool) {
	if len(blocks) < 2 {
		return blocks, nil, true
	}
	idxs := make([]int, 0, len(blocks)*3)
	seen := map[int]bool{}
	for _, b := range blocks {
		for pos := b.Start; pos <= b.End && pos < len(segs); pos++ {
			if !seen[pos] {
				seen[pos] = true
				idxs = append(idxs, pos)
			}
		}
	}
	sigs, ok := p.probeRangeHeadSignatures(segs, base, idxs)
	if !ok {
		return blocks, nil, false
	}
	groups := map[string][]rangeBlock{}
	order := make([]string, 0, len(blocks))
	for bi, b := range blocks {
		parts := make([]string, 0, b.End-b.Start+1)
		complete := true
		for pos := b.Start; pos <= b.End && pos < len(segs); pos++ {
			sig, ok := sigs[pos]
			if !ok {
				complete = false
				break
			}
			parts = append(parts, sig)
		}
		key := "block|" + strings.Join(parts, "||")
		if !complete {
			// 任一段缺签名就不与其他块合并；用块位置做唯一键。
			key = fmt.Sprintf("unique|%d", bi)
		}
		if _, exists := groups[key]; !exists {
			order = append(order, key)
		}
		groups[key] = append(groups[key], b)
	}
	reps := make([]rangeBlock, 0, len(order))
	equiv := map[rangeBlock][]rangeBlock{}
	for _, key := range order {
		g := groups[key]
		reps = append(reps, g[0])
		if len(g) > 1 {
			equiv[g[0]] = append([]rangeBlock(nil), g[1:]...)
		}
	}
	return reps, equiv, true
}

// expandEquivalentRangeResult 把代表块上得到的精确命中复制到内容等价的块。
func expandEquivalentRangeResult(res *RangeDetectResult, equiv map[rangeBlock][]rangeBlock, segs []Segment, base string) {
	if res == nil || len(equiv) == 0 {
		return
	}
	dropSet := map[int]bool{}
	for _, idx := range res.Drops {
		dropSet[idx] = true
	}
	blockSet := map[int]bool{}
	for _, idx := range res.BlockSegments {
		blockSet[idx] = true
	}
	for rep, dups := range equiv {
		width := rep.End - rep.Start
		for _, db := range dups {
			if db.End-db.Start != width {
				continue
			}
			for off := 0; off <= width; off++ {
				if rep.Start+off >= len(segs) || db.Start+off >= len(segs) {
					continue
				}
				rs := segs[rep.Start+off]
				ds := segs[db.Start+off]
				if tr, ok := res.Trims[rs.Idx]; ok {
					nt := tr
					nt.Index = ds.Idx
					nt.SourceURL = segmentURL(base, ds.Name)
					res.Trims[ds.Idx] = nt
				}
				if dropSet[rs.Idx] {
					res.Drops = append(res.Drops, ds.Idx)
				}
				if blockSet[rs.Idx] {
					res.BlockSegments = append(res.BlockSegments, ds.Idx)
				}
				for _, rh := range res.RangeHits {
					if rh.Index == rs.Idx {
						nrh := rh
						nrh.Index = ds.Idx
						res.RangeHits = append(res.RangeHits, nrh)
					}
				}
			}
		}
	}
	res.Drops = uniqueInts(res.Drops)
	res.BlockSegments = uniqueInts(res.BlockSegments)
	sort.Slice(res.RangeHits, func(i, j int) bool {
		if res.RangeHits[i].Index != res.RangeHits[j].Index {
			return res.RangeHits[i].Index < res.RangeHits[j].Index
		}
		return res.RangeHits[i].Start < res.RangeHits[j].Start
	})
}

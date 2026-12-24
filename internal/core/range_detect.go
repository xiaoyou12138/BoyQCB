package core

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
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
	if p == nil || site == nil || len(site.AdTemplates) == 0 || len(segs) == 0 {
		return nil
	}
	res := &RangeDetectResult{Trims: map[int]SegmentTrim{}}
	blocks := shortDiscBlocks(segs, rangeMaxBlockSec)
	for _, blk := range blocks {
		media, err := p.readRangeBlock(segs, blk, base)
		if err != nil {
			res.Errors = append(res.Errors, fmt.Sprintf("%d-%d: %v", segs[blk.Start].Idx, segs[blk.End].Idx, err))
			// 失败时保守整块丢弃，宁可少一段，也不把未验证的广告留在净化流里。
			for i := blk.Start; i <= blk.End; i++ {
				res.FallbackDrops = append(res.FallbackDrops, segs[i].Idx)
			}
			continue
		}
		bestScore := math.MaxFloat64
		bestStart := -1
		bestTpl := -1
		for ti := range site.AdTemplates {
			st, score, ok := MatchAdTemplate(&site.AdTemplates[ti], media.Frames, media.FrameCount, media.FPS)
			if ok && score < bestScore {
				bestScore, bestStart, bestTpl = score, st, ti
			}
		}
		if bestStart < 0 || bestTpl < 0 {
			continue
		}
		tpl := &site.AdTemplates[bestTpl]
		adLen := int(math.Round(tpl.Duration * media.FPS))
		if adLen <= 0 {
			continue
		}
		adStart, adEnd := bestStart, bestStart+adLen
		segFrameStart := 0
		matchedSegs := make([]int, 0, blk.End-blk.Start+1)
		for j, n := range media.SegFrames {
			segStart := segFrameStart
			segEnd := segFrameStart + n
			segFrameStart = segEnd
			ls := maxInt(adStart, segStart) - segStart
			le := minInt(adEnd, segEnd) - segStart
			if le <= ls {
				continue
			}
			sg := segs[blk.Start+j]
			matchedSegs = append(matchedSegs, sg.Idx)
			res.RangeHits = append(res.RangeHits, SegmentRange{
				Index: sg.Idx, Start: round3(float64(ls) / media.FPS), End: round3(float64(le) / media.FPS), Kind: MarkAd,
			})
			switch {
			case ls == 0 && le == n:
				res.Drops = append(res.Drops, sg.Idx)
			case ls == 0:
				res.Trims[sg.Idx] = newSegmentTrim(sg.Idx, segmentURL(base, sg.Name), le, n, n, media.FPS)
			case le == n:
				res.Trims[sg.Idx] = newSegmentTrim(sg.Idx, segmentURL(base, sg.Name), 0, ls, n, media.FPS)
			default:
				// 当前媒体端点只支持删前缀/删尾部；段内中间广告保守整段丢弃。
				res.Drops = append(res.Drops, sg.Idx)
			}
		}
		for _, idx := range matchedSegs {
			res.BlockSegments = append(res.BlockSegments, idx)
		}
		if len(matchedSegs) > 0 {
			res.TemplateIDs = append(res.TemplateIDs, tpl.ID)
		}
	}
	res.Drops = uniqueInts(res.Drops)
	res.FallbackDrops = uniqueInts(res.FallbackDrops)
	res.BlockSegments = uniqueInts(res.BlockSegments)
	if len(res.Trims) == 0 && len(res.Drops) == 0 && len(res.FallbackDrops) == 0 && len(res.Errors) == 0 {
		return nil
	}
	return res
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

func (p *Parser) readRangeBlock(segs []Segment, blk rangeBlock, base string) (*rangeBlockMedia, error) {
	if p.Client == nil {
		return nil, fmt.Errorf("HTTP client 不可用")
	}
	out := &rangeBlockMedia{}
	nFrameBytes := templateThumbW * templateThumbH
	for i := blk.Start; i <= blk.End; i++ {
		raw, err := fetchTSResource(p.Client, segmentURL(base, segs[i].Name), p.UA, 160<<20)
		if err != nil {
			return nil, fmt.Errorf("抓取第 %d 段失败: %w", segs[i].Idx, err)
		}
		frames, count, fps, err := extractVideoFrames(raw)
		if err != nil {
			return nil, fmt.Errorf("解码第 %d 段失败: %w", segs[i].Idx, err)
		}
		if out.FPS == 0 {
			out.FPS = fps
		} else if math.Abs(out.FPS-fps) > 0.01 {
			return nil, fmt.Errorf("候选块内帧率不一致（%.3f/%.3f）", out.FPS, fps)
		}
		if len(frames) != count*nFrameBytes {
			return nil, fmt.Errorf("第 %d 段缩略帧尺寸异常", segs[i].Idx)
		}
		out.Frames = append(out.Frames, frames...)
		out.FrameCount += count
		out.SegFrames = append(out.SegFrames, count)
	}
	if out.FrameCount == 0 {
		return nil, fmt.Errorf("候选块没有视频帧")
	}
	return out, nil
}

func fetchTSResource(client *http.Client, rawurl, ua string, maxBytes int64) ([]byte, error) {
	if client == nil {
		return nil, fmt.Errorf("无 HTTP client")
	}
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
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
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
	return b, nil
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
	fpsOut, err := exec.CommandContext(ctx, "ffprobe", "-v", "error", "-select_streams", "v:0",
		"-show_entries", "stream=avg_frame_rate,r_frame_rate", "-of", "json", path).Output()
	if err != nil {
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
		return nil, 0, 0, fmt.Errorf("无法确定帧率")
	}
	// 等比缩放后居中补黑边：同一广告素材可能以 2:1、16:9 等不同画幅封装；
	// 直接拉伸会把同一个画面学成两个完全不同的缩略图，跨画幅复用会失效。
	vf := fmt.Sprintf("scale=%d:%d:force_original_aspect_ratio=decrease,pad=%d:%d:(ow-iw)/2:(oh-ih)/2:color=black,format=gray",
		templateThumbW, templateThumbH, templateThumbW, templateThumbH)
	cmd := exec.CommandContext(ctx, "ffmpeg", "-hide_banner", "-v", "error", "-i", path,
		"-map", "0:v:0", "-an", "-vf", vf, "-vsync", "0", "-f", "rawvideo", "pipe:1")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	frames, err := cmd.Output()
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
	h := sha256.New()
	for i := 0; i < totalFrames; i += templateSampleStep {
		thumb := append([]byte(nil), frames[i*n:(i+1)*n]...)
		samples = append(samples, TemplateSample{Time: float64(i) / fps, Thumb: thumb})
		h.Write(thumb)
	}
	id := "tpl_" + hex.EncodeToString(h.Sum(nil)[:8])
	return &AdTemplate{
		ID: id, Version: 1, Width: templateThumbW, Height: templateThumbH,
		FrameCount: totalFrames, FPS: fps, Duration: round6(float64(totalFrames) / fps),
		SampleEvery: float64(templateSampleStep) / fps, Samples: samples,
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

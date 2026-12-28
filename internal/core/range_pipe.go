package core

// S2：候选块的解码从「每段一个 ffprobe + 一个 ffmpeg」改成「整块/全部候选块一次 ffmpeg（stdin pipe 拼接）」，
// 帧率改从 TS 的 SPS VUI 取（H.264）或 PES DTS 反推，ffprobe 只在两者都拿不到时兜底；
// 逐段帧数（SegFrames）改由 TS 位的访问单元计数给出，并用解码总帧数交叉校验，绝不允许映射漂移。

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

// S3：扫描的并发单元。
//
// 一次扫描要把候选块的全部 TS 下载回来再解码：串行做时墙钟 ≈ Σ每块(下载+解码)。
// S2 已把每块的解码压到「一次 pipe + TS 位帧数校验」，但整体仍是串行；S3 把候选块按
// 总时长均衡切成至多 4 个连续单元，单元之间并行——每个单元自己做「下载本组全部段 →
// 一次 pipe 解码 → 逐块帧数交叉校验」，因此结果与串行版逐字节相同（见 s3 实测）。
//
// 并发上限必须是**进程级**的，不能只看单个扫描任务：
//   - 后台扫描 worker 有 2 个，测试页预览（syncScan）还会在请求路径上同步扫描；
//   - 每个任务都开 4 个单元、每个单元再让 ffmpeg 默认起十几线程，16 个逻辑核会被
//     瞬间占满，/api/clean 的热路径（文件命中 + 少量解析）就会被拖着排队；
//   - 所以这里用一个全进程共享的信号量 rangeScanUnitSem 限制同时运行的单元数，
//     并在并行时给每个 ffmpeg 指定解码线程数，最坏 4 单元 × 2 线程 = 8 线程。
const (
	rangeScanUnitLimit   = 4 // 进程级并发单元上限（所有扫描任务共享）
	rangeScanMaxUnits    = 4 // 单次扫描最多切几个单元
	rangeScanUnitThreads = 2 // 并行时每个单元内 ffmpeg 的解码线程数
	// rangeScanThreadsMax 是单元内解码线程数上限：4 单元时仍是 2 线程，
	// 单元更少时最多放到 8 线程，避免「只扫 2 块却只给 2 线程」白等。
	rangeScanThreadsMax = 8
)

var (
	// rangeScanUnitSem 是全进程共享的并发单元名额（后台 worker 与同步预览扫描共用）。
	rangeScanUnitSem = make(chan struct{}, rangeScanUnitLimit)
	// rangeFetchSem 限制「同时下载的候选段数」。单元并行(≤4) × 块内并行(≤4) 会瞬间打出 16 条连接，
	// 源站/中间层很容易直接拒绝（Conexión refused / backlog 满），进而触发保守整块丢弃。
	// 8 路既够跑满带宽，也不会把源站打崩。
	rangeFetchSem = make(chan struct{}, 8)
	// rangeScanUnits/rangeScanThreads 允许测试覆盖（生产值即上面两个常量）。
	rangeScanUnits   = rangeScanMaxUnits
	rangeScanThreads = rangeScanUnitThreads
)

// rangeUnitGroup 一个并发单元：连续的候选块（保持拼接顺序）+ 它们在 blocks 里的下标。
type rangeUnitGroup struct {
	idxs   []int
	blocks []rangeBlock
	dur    float64
}

// planRangeUnits 把候选块按总时长均衡切成至多 maxUnits 个连续单元。
// 用时长而不是字节数来均衡，是因为候选块的字节数要先下载才知道，而时长已由
// 播放列表给出且与帧数/字节数近似线性（同一片源码率稳定）。
func planRangeUnits(segs []Segment, blocks []rangeBlock, maxUnits int) []rangeUnitGroup {
	if len(blocks) == 0 {
		return nil
	}
	if maxUnits < 1 {
		maxUnits = 1
	}
	if maxUnits > len(blocks) {
		maxUnits = len(blocks)
	}
	durs := make([]float64, len(blocks))
	total := 0.0
	for i, b := range blocks {
		d := 0.0
		for k := b.Start; k <= b.End && k < len(segs); k++ {
			d += segs[k].Dur
		}
		durs[i] = d
		total += d
	}
	if maxUnits <= 1 || total <= 0 {
		g := rangeUnitGroup{dur: total}
		for i, b := range blocks {
			g.idxs = append(g.idxs, i)
			g.blocks = append(g.blocks, b)
		}
		return []rangeUnitGroup{g}
	}
	target := total / float64(maxUnits)
	out := make([]rangeUnitGroup, 0, maxUnits)
	cur := rangeUnitGroup{}
	for i, b := range blocks {
		// 已经攒够目标时长就收尾；或者剩下的块必须够给后面每个单元各留一块，避免空单元。
		if len(cur.blocks) > 0 && (cur.dur >= target || len(blocks)-i <= maxUnits-len(out)-1) {
			out = append(out, cur)
			cur = rangeUnitGroup{}
		}
		cur.idxs = append(cur.idxs, i)
		cur.blocks = append(cur.blocks, b)
		cur.dur += durs[i]
	}
	if len(cur.blocks) > 0 {
		out = append(out, cur)
	}
	return out
}

// thumbVideoFilter 与逐段解码的滤镜同构，只在最前面加 setsar=1。
//
// 拼接流里各段的 SAR 可能不一致（本工作集里有 39/40 与 0/1 混排），scale 的
// force_original_aspect_ratio 会按整条流的初始 SAR 推目标尺寸，导致后续块被缩成
// 31x13（单独解码是 32x13），再 pad 到 32x18 后整块像素全变。setsar=1 先把 SAR 拉平成 1:1，
// 拼接线两侧就与逐段解码逐字节一致（见 docs/range-clean/verify/s2-pipe-decode.md 的实测）。
func thumbVideoFilter() string {
	return "setsar=1," + thumbVideoFilterBase()
}

// thumbVideoFilterBase 是逐段解码/学习沿用的滤镜（不含 setsar），保证既有模板口径不变。
func thumbVideoFilterBase() string {
	return fmt.Sprintf("scale=%d:%d:force_original_aspect_ratio=decrease,pad=%d:%d:(ow-iw)/2:(oh-ih)/2:color=black,format=gray",
		templateThumbW, templateThumbH, templateThumbW, templateThumbH)
}

// decodeThumbFramesPipe 把 parts 顺序拼成一条 MPEG-TS 流交给单个 ffmpeg，解出 32x18 灰度帧。
// 返回的字节数一定是 templateThumbW*templateThumbH 的整数倍。
// 此入口不限制解码线程数（单单元/逐块/逐段路径沿用，与 S2 完全等价）。
func decodeThumbFramesPipe(ctx context.Context, parts [][]byte) ([]byte, error) {
	return decodeThumbFramesPipeThreads(ctx, parts, 0)
}

// decodeThumbFramesPipeThreads 与 decodeThumbFramesPipe 解码口径相同，
// threads > 0 时给 ffmpeg 指定解码线程数（并行单元下用来给请求路径留 CPU），0 表示不指定。
func decodeThumbFramesPipeThreads(ctx context.Context, parts [][]byte, threads int) ([]byte, error) {
	if len(parts) == 0 {
		return nil, fmt.Errorf("没有输入数据")
	}
	total := 0
	for _, p := range parts {
		total += len(p)
	}
	if total == 0 {
		return nil, fmt.Errorf("输入为空")
	}
	buf := make([]byte, 0, total)
	for _, p := range parts {
		buf = append(buf, p...)
	}
	ffmpegPath, err := mediaExecPath("ffmpeg")
	if err != nil {
		return nil, err
	}
	args := []string{"-hide_banner", "-v", "error"}
	if threads > 0 {
		args = append(args, "-threads", strconv.Itoa(threads))
	}
	args = append(args, "-f", "mpegts", "-i", "pipe:0",
		"-map", "0:v:0", "-an", "-vf", thumbVideoFilter())
	args = append(args, videoFPSArgs(ffmpegPath)...)
	args = append(args, "-f", "rawvideo", "pipe:1")
	cmd := exec.CommandContext(ctx, ffmpegPath, args...)
	cmd.Stdin = bytes.NewReader(buf)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	frames, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("ffmpeg 拼接解码失败: %v %s", err, strings.TrimSpace(stderr.String()))
	}
	n := templateThumbW * templateThumbH
	if len(frames) == 0 || len(frames)%n != 0 {
		return nil, fmt.Errorf("拼接解码输出长度异常: %d", len(frames))
	}
	return frames, nil
}

// rangeBlockInput 一个候选块的抓取结果与 TS 位信号。
type rangeBlockInput struct {
	block     rangeBlock
	raw       [][]byte
	segFrames []int
	fps       float64
	codec     string
	media     *rangeBlockMedia
	err       error
	// needPerSeg：TS 位拿不到帧数（fMP4/CMAF 段、加密封装等）→ 不做拼接映射，
	// 直接退回逐段解码，用解码结果当帧数（与旧实现等价，保证不会因为换了取帧方式而误删）。
	needPerSeg bool
	// decodeFallback 记录这块最终走了逐段兜底（trace/诊断用）
	decodeFallback bool
	// cacheKey 是「块内容签名」缓存键；非空表示可以把解出的缩略帧写回缓存复用。
	cacheKey string
	// fromBlockCache 表示这份 media 直接来自缓存（不需要再解码、也不需要再写回）。
	fromBlockCache bool
}

// collectRangeBlockInputs 抓取候选块的全部段，并用零解码的方式读出逐段帧数与帧率。
// blockPositions 返回该块覆盖的 playlist 下标（用于按段取内容签名）。
func blockPositions(blk rangeBlock) []int {
	out := make([]int, 0, blk.End-blk.Start+1)
	for pos := blk.Start; pos <= blk.End; pos++ {
		out = append(out, pos)
	}
	return out
}

func (p *Parser) collectRangeBlockInputs(segs []Segment, blocks []rangeBlock, base, subdir string) []*rangeBlockInput {
	out := make([]*rangeBlockInput, len(blocks))
	// 任何提前返回都必须把剩余块填成「带 error 的空输入」：
	// 调用方（decodeRangeBlockInputs）会遍历全部元素并读 in.err，nil 元素会直接 panic。
	abort := func(from int, err error) []*rangeBlockInput {
		for k := from; k < len(blocks); k++ {
			if out[k] == nil {
				out[k] = &rangeBlockInput{block: blocks[k], err: err}
			}
		}
		return out
	}
	for bi, blk := range blocks {
		in := &rangeBlockInput{block: blk}
		out[bi] = in
		// 先看「块内容签名」缓存：模板调参/重建扫描记录时，同一块没必要反复下载几十 MB。
		if rangeBlockCacheOn() {
			if sigs, ok := p.probeRangeHeadSignatures(segs, base, blockPositions(blk)); ok {
				if key := rangeBlockCacheKey(sigs, blk); key != "" {
					in.cacheKey = key
					if media, hit := p.loadRangeBlockCache(subdir, key); hit {
						in.media = media
						in.fps = media.FPS
						in.segFrames = media.SegFrames
						in.fromBlockCache = true
						StartSpan("readRangeBlock.blockCacheHit", "from", segs[blk.Start].Idx,
							"frames", media.FrameCount).End()
						continue
					}
				}
			}
		}
		nSeg := blk.End - blk.Start + 1
		// 同一块内的段互不依赖，最多 4 路并发抓取；解码时仍按原段序拼接，
		// 因此帧号/逐段映射与串行下载完全一致。对 2–3 段的候选块可直接少等 1–2 个 RTT。
		type fetchedSeg struct {
			raw []byte
			err error
		}
		fetched := make([]fetchedSeg, nSeg)
		fetchSem := make(chan struct{}, 4)
		var fwg sync.WaitGroup
		for k := 0; k < nSeg; k++ {
			fwg.Add(1)
			go func(k int) {
				defer fwg.Done()
				fetchSem <- struct{}{}
				defer func() { <-fetchSem }()
				rangeFetchSem <- struct{}{}
				defer func() { <-rangeFetchSem }()
				i := blk.Start + k
				url := segmentURL(base, segs[i].Name)
				fSpan := StartSpan("readRangeBlock.fetch", "seg", segs[i].Idx, "dur", segs[i].Dur)
				raw, err := fetchTSResource(p.Client, url, p.UA, 160<<20)
				fSpan.End("bytes", len(raw), "err", errStr(err))
				fetched[k] = fetchedSeg{raw: raw, err: err}
			}(k)
		}
		fwg.Wait()
		for k := 0; k < nSeg; k++ {
			i := blk.Start + k
			if fetched[k].err != nil {
				in.err = fmt.Errorf("抓取第 %d 段失败: %w", segs[i].Idx, fetched[k].err)
				return abort(bi, in.err)
			}
			raw := fetched[k].raw
			pSpan := StartSpan("readRangeBlock.tsProbe", "seg", segs[i].Idx, "bytes", len(raw))
			pr := probeTSStream(raw)
			pSpan.End("frames", pr.Frames, "fps_sps", pr.FPSFromSPS, "fps_dts", pr.FPSFromDTS,
				"codec", pr.Codec, "err", pr.Err)
			if pr.Frames <= 0 {
				// 不判失败：交给逐段解码自证（见 needPerSeg）。
				in.needPerSeg = true
				in.raw = append(in.raw, raw)
				in.segFrames = append(in.segFrames, 0)
				continue
			}
			if in.codec == "" {
				in.codec = pr.Codec
			} else if pr.Codec != "" && pr.Codec != in.codec {
				in.err = fmt.Errorf("候选块内编码不一致（%s/%s）", in.codec, pr.Codec)
				return abort(bi, in.err)
			}
			fps := pr.FPS()
			if fps > 0 {
				if in.fps == 0 {
					in.fps = fps
				} else if diffFPS(in.fps, fps) > 0.01 {
					in.err = fmt.Errorf("候选块内帧率不一致（%.3f/%.3f）", in.fps, fps)
					return abort(bi, in.err)
				}
			}
			in.raw = append(in.raw, raw)
			in.segFrames = append(in.segFrames, pr.Frames)
		}
		if in.fps == 0 {
			// TS 里既没有 SPS VUI 也没有 DTS（罕见）：这一块退回 ffprobe。
			fbSpan := StartSpan("readRangeBlock.fpsFallback", "from", segs[blk.Start].Idx, "to", segs[blk.End].Idx)
			fps, err := probeFPSFromParts(in.raw)
			fbSpan.End("fps", fps, "err", errStr(err))
			if err != nil {
				in.err = fmt.Errorf("无法确定帧率: %w", err)
				return abort(bi, in.err)
			}
			in.fps = fps
		}
	}
	return out
}

// probeFPSFromParts 把若干段字节落到临时文件后用 ffprobe 读帧率（只在 TS 位拿不到帧率时调用）。
func probeFPSFromParts(parts [][]byte) (float64, error) {
	if len(parts) == 0 {
		return 0, fmt.Errorf("没有输入数据")
	}
	tmp, err := os.CreateTemp("", "qcb-range-fps-*.ts")
	if err != nil {
		return 0, err
	}
	path := tmp.Name()
	for _, b := range parts {
		if _, err = tmp.Write(b); err != nil {
			break
		}
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(path)
		return 0, err
	}
	defer os.Remove(path)
	return probeFPSFile(path)
}

// probeFPSFile 只用 ffprobe 读帧率：SPS VUI 与 DTS 都拿不到时才调用（也是 HEVC 的兜底路径）。
func probeFPSFile(path string) (float64, error) {
	ctx, cancel := context.WithTimeout(context.Background(), defaultTemplateTimeout())
	defer cancel()
	probeSpan := StartSpan("decoder.ffprobe_fps", "file_bytes", traceFileSize(path))
	probeCmd, err := mediaCommand(ctx, "ffprobe", "-v", "error", "-select_streams", "v:0",
		"-show_entries", "stream=avg_frame_rate,r_frame_rate", "-of", "json", path)
	if err != nil {
		probeSpan.End("err", err.Error())
		return 0, err
	}
	fpsOut, err := probeCmd.Output()
	if err != nil {
		probeSpan.End("err", "ffprobe_failed")
		return 0, fmt.Errorf("ffprobe 不可用或输入异常: %v", err)
	}
	var info struct {
		Streams []struct {
			Avg string `json:"avg_frame_rate"`
			R   string `json:"r_frame_rate"`
		} `json:"streams"`
	}
	if json.Unmarshal(fpsOut, &info) != nil || len(info.Streams) == 0 {
		return 0, fmt.Errorf("ffprobe 未返回视频流")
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
		return 0, fmt.Errorf("无法确定帧率")
	}
	probeSpan.End("fps", fps)
	return fps, nil
}

// decodeRangeBlockInputs 解码一个单元里的候选块。优先「该单元全部候选块一次 pipe」，
// 失败或帧数对不上时逐块、再逐段降级。threads/unit 只影响 ffmpeg 线程数与 trace 标注。
func (p *Parser) decodeRangeBlockInputs(inputs []*rangeBlockInput, threads, unit int) (string, error) {
	alive := make([]*rangeBlockInput, 0, len(inputs))
	for _, in := range inputs {
		// 已经由「块内容缓存」命中的输入不需要再解码。
		if in.err == nil && in.media == nil {
			alive = append(alive, in)
		}
	}
	if len(alive) == 0 {
		// 全部来自缓存（或全部失败）都算「没有需要解码的块」。
		for _, in := range inputs {
			if in.media != nil {
				return "cache", nil
			}
		}
		// 把第一个失败原因带出去：上层只会把它写进 scans/*.json 的 errors，
		// 如果这里只说「没有可解码的候选块」，线上无法区分 404 / 连接重置 / 编码不一致。
		reason := "原因未知"
		for _, in := range inputs {
			if in != nil && in.err != nil {
				reason = in.err.Error()
				break
			}
		}
		return "", fmt.Errorf("没有可解码的候选块: %s", reason)
	}
	n := templateThumbW * templateThumbH
	pipeable := make([]*rangeBlockInput, 0, len(alive))
	for _, in := range alive {
		if !in.needPerSeg {
			pipeable = append(pipeable, in)
		}
	}

	// ---- 方案 B：全部候选块一次 pipe
	if len(pipeable) > 1 {
		parts := make([][]byte, 0, 8)
		want := 0
		for _, in := range pipeable {
			parts = append(parts, in.raw...)
			for _, c := range in.segFrames {
				want += c
			}
		}
		dSpan := StartSpan("readRangeBlock.decode", "mode", "pipeAll", "parts", len(parts), "expect", want,
			"unit", unit, "threads", threads)
		ctx, cancel := context.WithTimeout(context.Background(), decodeTimeout(len(parts)))
		frames, err := decodeThumbFramesPipeThreads(ctx, parts, threads)
		cancel()
		if err == nil {
			got := len(frames) / n
			dSpan.End("frames", got, "out_bytes", len(frames))
			if got == want {
				off := 0
				for _, in := range pipeable {
					cnt := 0
					for _, c := range in.segFrames {
						cnt += c
					}
					in.media = &rangeBlockMedia{
						Frames: frames[off*n : (off+cnt)*n], FrameCount: cnt, FPS: in.fps, SegFrames: in.segFrames,
					}
					off += cnt
				}
				// 剩下 needPerSeg 的块单独走逐块/逐段
				for _, in := range alive {
					if in.media != nil {
						continue
					}
					if err := p.decodeOneBlockPerBlockOrSeg(in, threads, unit); err != nil {
						in.err = err
					}
				}
				return "pipeAll", nil
			}
			dSpan.Attr("frames_mismatch", true)
		} else {
			dSpan.End("err", err.Error())
		}
	}

	// ---- 方案 A：每块一次 pipe（needPerSeg 的块直接走逐块/逐段）
	mode := "pipeBlock"
	for _, in := range alive {
		if in.media != nil {
			continue
		}
		if in.needPerSeg {
			if err := p.decodeOneBlockPerBlockOrSeg(in, threads, unit); err != nil {
				in.err = err
			}
			mode = "perSeg"
			continue
		}
		if err := p.decodeOneBlockPerBlockOrSeg(in, threads, unit); err != nil {
			in.err = err
			mode = "perSeg"
			continue
		}
		if in.media != nil && in.decodeFallback {
			mode = "perSeg"
		}
	}
	return mode, nil
}

// decodeOneBlockPerBlockOrSeg 单块解码：先该块一次 pipe（配 TS 位帧数做映射校验），
// 失败或帧数对不上就退回逐段解码——逐段解码直接用既有 extractVideoFrames（自动识别封装、
// 自带 ffprobe 帧率），因此这条兜底路径的能力**不低于旧实现**。
func (p *Parser) decodeOneBlockPerBlockOrSeg(in *rangeBlockInput, threads, unit int) error {
	n := templateThumbW * templateThumbH
	want := 0
	for _, c := range in.segFrames {
		want += c
	}
	if !in.needPerSeg {
		dSpan := StartSpan("readRangeBlock.decode", "mode", "pipeBlock", "parts", len(in.raw), "expect", want,
			"unit", unit, "threads", threads)
		ctx, cancel := context.WithTimeout(context.Background(), decodeTimeout(len(in.raw)))
		frames, err := decodeThumbFramesPipeThreads(ctx, in.raw, threads)
		cancel()
		if err == nil {
			got := len(frames) / n
			dSpan.End("frames", got, "out_bytes", len(frames))
			if got == want {
				in.media = &rangeBlockMedia{Frames: frames, FrameCount: got, FPS: in.fps, SegFrames: in.segFrames}
				return nil
			}
			dSpan.Attr("frames_mismatch", true)
		} else {
			dSpan.End("err", err.Error())
		}
	}

	// 逐段兜底：帧数以解码结果为准（旧口径）
	in.decodeFallback = true
	framesAll := make([]byte, 0, want*n)
	counts := make([]int, 0, len(in.raw))
	for k, raw := range in.raw {
		sSpan := StartSpan("readRangeBlock.decode", "mode", "perSeg", "parts", 1)
		fr, cnt, fps, derr := extractVideoFrames(raw)
		sSpan.End("frames", cnt, "err", errStr(derr))
		if derr != nil {
			return fmt.Errorf("解码第 %d 段失败: %w", in.block.Start+k+1, derr)
		}
		if in.fps == 0 && fps > 0 {
			in.fps = fps
		}
		framesAll = append(framesAll, fr...)
		counts = append(counts, cnt)
	}
	in.segFrames = counts
	in.media = &rangeBlockMedia{Frames: framesAll, FrameCount: len(framesAll) / n, FPS: in.fps, SegFrames: counts}
	return nil
}

func decodeTimeout(parts int) time.Duration {
	d := defaultTemplateTimeout()
	if parts > 0 {
		d += time.Duration(parts) * 2 * time.Second
	}
	return d
}

func diffFPS(a, b float64) float64 {
	d := a - b
	if d < 0 {
		return -d
	}
	return d
}

// readRangeBlocks 读候选块：抓取 + TS 位帧数/帧率 + 一次 pipe 解码。
//
// S3：候选块按总时长切成至多 rangeScanUnits 个连续单元并行处理，并发名额来自
// 进程级信号量 rangeScanUnitSem；只有 1 个单元时不占名额、ffmpeg 用默认线程数，
// 与 S2 完全等价（语料里单块的片源走的就是这条）。
func (p *Parser) readRangeBlocks(segs []Segment, blocks []rangeBlock, base, subdir string) ([]*rangeBlockMedia, []error) {
	if p.Client == nil {
		errs := make([]error, len(blocks))
		for i := range errs {
			errs[i] = fmt.Errorf("HTTP client 不可用")
		}
		return nil, errs
	}
	if len(blocks) == 0 {
		return nil, nil
	}
	groups := planRangeUnits(segs, blocks, rangeScanUnits)
	if len(groups) <= 1 {
		rangeScanUnitSem <- struct{}{}
		m, e := p.readRangeBlockGroup(segs, blocks, base, subdir, 0, -1)
		<-rangeScanUnitSem
		return m, e
	}
	// 单元数少时把空闲核让给 ffmpeg：4 单元 ×2 线程 = 8 线程是「后台扫描占满机器」时的口径；
	// 只有 2 个单元（快速预筛的常见形态）时 2 线程会明显拖长单块解码，按核数上调。
	threads := rangeScanThreads
	if threads > 0 {
		if n := runtime.NumCPU() / len(groups); n > threads {
			threads = n
		}
		if threads > rangeScanThreadsMax {
			threads = rangeScanThreadsMax
		}
	}
	medias := make([]*rangeBlockMedia, len(blocks))
	errs := make([]error, len(blocks))
	var wg sync.WaitGroup
	for gi := range groups {
		g := groups[gi]
		wg.Add(1)
		go func(gi int, g rangeUnitGroup) {
			defer wg.Done()
			span := StartSpan("readRangeBlock.unit", "unit", gi, "blocks", len(g.blocks),
				"dur", round3(g.dur), "limit", rangeScanUnitLimit)
			waitFrom := time.Now()
			rangeScanUnitSem <- struct{}{}
			waitMs := float64(time.Since(waitFrom).Microseconds()) / 1000
			m, e := p.readRangeBlockGroup(segs, g.blocks, base, subdir, threads, gi)
			<-rangeScanUnitSem
			frames, errN := 0, 0
			for k, bi := range g.idxs {
				medias[bi], errs[bi] = m[k], e[k]
				if m[k] != nil {
					frames += m[k].FrameCount
				}
				if e[k] != nil {
					errN++
				}
			}
			span.End("wait_ms", waitMs, "frames", frames, "errs", errN)
		}(gi, g)
	}
	wg.Wait()
	return medias, errs
}

// readRangeBlockGroup 顺序处理一组连续候选块（= 一个并发单元）：
// 抓取 + TS 位帧数/帧率 + 一次 pipe 解码 + 逐块映射校验。
// threads>0 时给 ffmpeg 指定解码线程数；unit 只用于 trace 归类（-1 表示非并行单元）。
func (p *Parser) readRangeBlockGroup(segs []Segment, blocks []rangeBlock, base, subdir string, threads, unit int) ([]*rangeBlockMedia, []error) {
	inputs := p.collectRangeBlockInputs(segs, blocks, base, subdir)
	if _, err := p.decodeRangeBlockInputs(inputs, threads, unit); err != nil {
		errs := make([]error, len(blocks))
		for i := range errs {
			errs[i] = err
		}
		// 保持返回切片与 blocks 等长：并行单元调用方会按块下标写入 medias[bi]/errs[bi]，
		// 返回 nil 会在「整个单元都抓取/解码失败」时越界 panic，连带打死后台扫描 worker。
		return make([]*rangeBlockMedia, len(blocks)), errs
	}
	medias := make([]*rangeBlockMedia, len(blocks))
	errs := make([]error, len(blocks))
	for i, in := range inputs {
		if in.err != nil {
			errs[i] = in.err
			continue
		}
		if in.media == nil || in.media.FrameCount == 0 {
			errs[i] = fmt.Errorf("候选块没有视频帧")
			continue
		}
		// 刚刚解出来的块写回缓存：下次换模板/重建记录时不用再下几十 MB。
		// 只缓存「整块一次 pipe 或用 TS 位帧数校验通过」的结果（needPerSeg 的逐段兜底也可缓存，
		// 因为 SegFrames 就来自解码本身，自洽）。失败时不会走到这里。
		if !in.fromBlockCache && in.cacheKey != "" {
			if err := p.saveRangeBlockCache(subdir, in.cacheKey, in.media); err != nil {
				StartSpan("readRangeBlock.blockCacheSave").End("err", errStr(err))
			}
		}
		medias[i] = in.media
	}
	return medias, errs
}

// readRangeBlock 单块版本（保留给只关心一个块的调用方与测试）。
func (p *Parser) readRangeBlock(segs []Segment, blk rangeBlock, base string) (*rangeBlockMedia, error) {
	medias, errs := p.readRangeBlocks(segs, []rangeBlock{blk}, base, "")
	if len(errs) > 0 && errs[0] != nil {
		return nil, errs[0]
	}
	if len(medias) == 0 || medias[0] == nil {
		return nil, fmt.Errorf("候选块没有视频帧")
	}
	return medias[0], nil
}

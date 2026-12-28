package core

// 实验 1 与实验 2：
//
//   实验 1：每块一个 ffmpeg（拼接/pipe 输入）vs 每段一个进程；以及能否去掉逐段 ffprobe
//           （用 SPS VUI 帧率 / PES DTS 间隔 / -count_packets 替代）。
//   实验 2：裁剪校验 -count_frames（全解码）vs -count_packets vs Go 内数 TS 帧，
//           并注入真实错误证明替代方案仍能抓到帧数不对。
//
//	go test ./internal/core -run 'TestBenchExp12' -v -timeout 1800s

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

// bxCandidateBlocks 返回片源 A 的候选短块（含已落盘片段）。
func bxCandidateBlocks(t *testing.T, c *bxFilmCorpus) [][2]int {
	segs := make([]Segment, len(c.Segs))
	for i, s := range c.Segs {
		segs[i] = Segment{Idx: s.Idx, Dur: s.Dur, Disc: s.Disc, DiscPair: s.DiscPair}
	}
	raw := shortDiscBlocks(segs, rangeMaxBlockSec)
	out := make([][2]int, len(raw))
	for i, b := range raw {
		out[i] = [2]int{b.Start, b.End}
	}
	return out
}

// bxSegRange 把块（0-based 索引区间）换成 1-based 段号区间。
func bxSegRange(c *bxFilmCorpus, blk [2]int) (int, int) {
	return c.Segs[blk[0]].Idx, c.Segs[blk[1]].Idx
}

func bxSegIndexByID(c *bxFilmCorpus, idx int) int {
	for i, s := range c.Segs {
		if s.Idx == idx {
			return i
		}
	}
	return -1
}

// bxPipeDecode 把一段字节流从 stdin 喂给 ffmpeg，输出 32x18 灰度帧。
func bxPipeDecode(t *testing.T, data []byte, extra ...string) ([]byte, time.Duration, error) {
	vf := fmt.Sprintf("scale=%d:%d:force_original_aspect_ratio=decrease,pad=%d:%d:(ow-iw)/2:(oh-ih)/2:color=black,format=gray",
		templateThumbW, templateThumbH, templateThumbW, templateThumbH)
	args := []string{"-hide_banner", "-v", "error", "-f", "mpegts", "-i", "pipe:0",
		"-map", "0:v:0", "-an"}
	args = append(args, extra...)
	args = append(args, "-vf", vf)
	args = append(args, videoFPSArgs(bxFFmpegPath(t))...)
	args = append(args, "-f", "rawvideo", "pipe:1")
	cmd := exec.Command(bxFFmpegPath(t), args...)
	var errBuf bytes.Buffer
	cmd.Stderr = &errBuf
	pr, pw := io.Pipe()
	cmd.Stdin = pr
	var out bytes.Buffer
	cmd.Stdout = &out
	start := time.Now()
	if err := cmd.Start(); err != nil {
		return nil, 0, err
	}
	go func() {
		_, _ = pw.Write(data)
		_ = pw.Close()
	}()
	err := cmd.Wait()
	d := time.Since(start)
	if err != nil {
		return nil, d, fmt.Errorf("%v %s", err, errBuf.String())
	}
	return out.Bytes(), d, nil
}

// bxDecodeFile 用文件输入解码（每段一进程的现网模式）。
func bxDecodeFile(t *testing.T, path string) ([]byte, time.Duration, error) {
	vf := fmt.Sprintf("scale=%d:%d:force_original_aspect_ratio=decrease,pad=%d:%d:(ow-iw)/2:(oh-ih)/2:color=black,format=gray",
		templateThumbW, templateThumbH, templateThumbW, templateThumbH)
	args := []string{"-hide_banner", "-v", "error", "-i", path, "-map", "0:v:0", "-an", "-vf", vf}
	args = append(args, videoFPSArgs(bxFFmpegPath(t))...)
	args = append(args, "-f", "rawvideo", "pipe:1")
	cmd := exec.Command(bxFFmpegPath(t), args...)
	var errBuf bytes.Buffer
	cmd.Stderr = &errBuf
	start := time.Now()
	out, err := cmd.Output()
	d := time.Since(start)
	if err != nil {
		return nil, d, fmt.Errorf("%v %s", err, errBuf.String())
	}
	return out, d, nil
}

func TestBenchExp12(t *testing.T) {
	c := bxLoadCorpus(t, "A")
	srcDir := bxDir(t, "srcA")
	blocks := bxCandidateBlocks(t, c)
	outDir := bxOut(t, "exp1")

	const npx = templateThumbW * templateThumbH

	type modeRes struct {
		Mode       string  `json:"mode"`
		Processes  int     `json:"processes"`
		WallMs     float64 `json:"wall_ms"`
		Frames     int     `json:"frames"`
		Bytes      int     `json:"out_bytes"`
		Identical  bool    `json:"identical_to_baseline"`
		Note       string  `json:"note,omitempty"`
	}
	results := []modeRes{}

	// ---------- 基线：每段一个 ffprobe + 一个 ffmpeg（现网 readRangeBlock） ----------
	baseFrames := map[int][]byte{} // seg -> frames
	start := time.Now()
	tProbe := time.Duration(0)
	for _, blk := range blocks {
		for i := blk[0]; i <= blk[1]; i++ {
			s := c.Segs[i]
			path := filepath.Join(srcDir, s.File)
			// ffprobe（现网每段都跑）
			cmd := exec.Command(bxFFprobePath(t), "-v", "error", "-select_streams", "v:0",
				"-show_entries", "stream=avg_frame_rate,r_frame_rate", "-of", "json", path)
			ps := time.Now()
			_, _ = cmd.Output()
			tProbe += time.Since(ps)
			fr, _, err := bxDecodeFile(t, path)
			if err != nil {
				t.Fatalf("decode %s: %v", s.File, err)
			}
			baseFrames[s.Idx] = fr
		}
	}
	baseWall := time.Since(start)
	baseN := 0
	for _, fr := range baseFrames {
		baseN += len(fr) / npx
	}
	// 基线按块拼接，用于和 pipe 模式逐字节比对
	var baseAll []byte
	for _, blk := range blocks {
		for i := blk[0]; i <= blk[1]; i++ {
			baseAll = append(baseAll, baseFrames[c.Segs[i].Idx]...)
		}
	}
	results = append(results, modeRes{Mode: "逐段 ffprobe+ffmpeg（现网）", Processes: len(baseFrames) * 2,
		WallMs: ms(baseWall), Frames: baseN, Bytes: len(baseAll), Identical: true})
	t.Logf("基线：%d 段 / %d 帧 / %.0fms（其中 ffprobe %.0fms）", len(baseFrames), baseN, ms(baseWall), ms(tProbe))

	// ---------- 每块一个进程（pipe 输入拼接块） ----------
	for _, variant := range []struct {
		Name string
		All  bool
	}{{"逐块 pipe（每块 1 个 ffmpeg）", false}, {"全片一次 pipe（1 个 ffmpeg）", true}} {
		start = time.Now()
		frames := 0
		procs := 0
		identical := true
		var stitched []byte
		build := func(segs []bxSeg) []byte {
			var parts [][]byte
			for _, s := range segs {
				parts = append(parts, bxReadFile(t, srcDir, s.File))
			}
			return bxConcat(parts...)
		}
		if variant.All {
			allSegs := []bxSeg{}
			for _, blk := range blocks {
				allSegs = append(allSegs, c.Segs[blk[0]:blk[1]+1]...)
			}
			data := build(allSegs)
			out, _, err := bxPipeDecode(t, data)
			procs++
			if err != nil {
				t.Fatalf("%s: %v", variant.Name, err)
			}
			frames = len(out) / npx
			stitched = out
		} else {
			for _, blk := range blocks {
				data := build(c.Segs[blk[0] : blk[1]+1])
				out, _, err := bxPipeDecode(t, data)
				procs++
				if err != nil {
					t.Fatalf("%s: %v", variant.Name, err)
				}
				frames += len(out) / npx
				stitched = append(stitched, out...)
			}
		}
		wall := time.Since(start)
		if frames != baseN {
			identical = false
		}
		// 逐字节比对（缩略帧内容是否与「每段一进程」完全一致）
		if len(stitched) == len(baseAll) {
			diff := 0
			for i := range stitched {
				if stitched[i] != baseAll[i] {
					diff++
				}
			}
			if diff > 0 {
				identical = false
				t.Logf("%s: 帧数据有 %d 字节不同（共 %d）", variant.Name, diff, len(baseAll))
			}
		} else {
			identical = false
			t.Logf("%s: 输出长度 %d != 基线 %d", variant.Name, len(stitched), len(baseAll))
		}
		results = append(results, modeRes{Mode: variant.Name, Processes: procs, WallMs: ms(wall),
			Frames: frames, Bytes: len(stitched), Identical: identical,
			Note: fmt.Sprintf("帧数差 %+d", frames-baseN)})
		t.Logf("%s：%d 进程 / %d 帧（基线 %d）/ %.0fms", variant.Name, procs, frames, baseN, ms(wall))
		// 保存一次产物供逐帧比对
		if !variant.All {
			_ = os.WriteFile(filepath.Join(outDir, "blockpipe_frames.raw"), stitched, 0644)
		}
	}

	// ---------- 去掉逐段 ffprobe：SPS / DTS / -count_packets 三种替代 ----------
	type fpsRow struct {
		Seg      int     `json:"seg"`
		FFprobe  float64 `json:"ffprobe_fps"`
		ProbeMs  float64 `json:"ffprobe_ms"`
		SPS      float64 `json:"sps_fps"`
		DTS      float64 `json:"dts_fps"`
		Packets  int     `json:"packets"`
		ParseMs  float64 `json:"go_parse_ms"`
		Frames   int     `json:"slice_frames"`
		Keyfr    int     `json:"keyframes"`
	}
	fpsRows := []fpsRow{}
	sumProbe, sumParse := time.Duration(0), time.Duration(0)
	for _, blk := range blocks {
		for i := blk[0]; i <= blk[1]; i++ {
			s := c.Segs[i]
			path := filepath.Join(srcDir, s.File)
			// ffprobe 基准
			cmd := exec.Command(bxFFprobePath(t), "-v", "error", "-select_streams", "v:0",
				"-show_entries", "stream=avg_frame_rate", "-of", "default=nw=1:nk=1", path)
			ps := time.Now()
			outb, _ := cmd.Output()
			pm := time.Since(ps)
			sumProbe += pm
			fpsProbe := 0.0
			if len(outb) > 0 {
				first := strings.TrimSpace(strings.Split(string(outb), "\n")[0])
				fpsProbe = parseRational(first)
			}
			// Go 侧：SPS + DTS + 切片帧数
			raw := bxReadFile(t, srcDir, s.File)
			gs := time.Now()
			info := bxParseTS(raw)
			gp := time.Since(gs)
			sumParse += gp
			fpsRows = append(fpsRows, fpsRow{Seg: s.Idx, FFprobe: fpsProbe, ProbeMs: ms(pm),
				SPS: info.FPSFromSPS, DTS: info.FPSFromDTS, Packets: info.PESVideo,
				ParseMs: ms(gp), Frames: info.SliceFrames, Keyfr: info.Keyframes})
			t.Logf("段 %d: ffprobe=%.3f SPS=%.3f DTS=%.3f 切片帧=%d PES=%d 关键帧=%d | ffprobe %.1fms vs Go %.1fms",
				s.Idx, fpsProbe, info.FPSFromSPS, info.FPSFromDTS, info.SliceFrames, info.PESVideo,
				info.Keyframes, ms(pm), ms(gp))
		}
	}
	bxWriteJSON(t, filepath.Join(outDir, "fps_sources.json"), fpsRows)
	t.Logf("帧率来源成本：ffprobe 合计 %.0fms，Go 解析合计 %.0fms（每段 %.2fms）", ms(sumProbe), ms(sumParse),
		ms(sumParse)/float64(len(fpsRows)))

	bxWriteJSON(t, filepath.Join(outDir, "exp1_modes.json"), results)

	// ================= 实验 2：裁剪帧数校验 =================
	bxExpFrameCheck(t, c)
}

// bxEncodeTrim 复刻 MaterializeSegmentTrim 的 ffmpeg 命令行，便于注入错误。
func bxEncodeTrim(t *testing.T, in, out string, startFrame, endFrame int, hasAudio bool) time.Duration {
	vf := fmt.Sprintf("trim=start_frame=%d:end_frame=%d,setpts=PTS-STARTPTS", startFrame, endFrame)
	args := []string{"-hide_banner", "-y", "-v", "error", "-i", in, "-map", "0:v:0"}
	if hasAudio {
		// 与线上一致的音频切片：起点多退 1024 个采样抵消 AAC 编码器前置延迟
		normStart := float64(startFrame)/25.0 + 1024.0/44100.0
		normEnd := float64(endFrame) / 25.0
		af := fmt.Sprintf("asetpts=PTS-STARTPTS,atrim=start=%.6f:end=%.6f,asetpts=PTS-STARTPTS", normStart, normEnd)
		args = append(args, "-map", "0:a:0", "-af", af)
	}
	args = append(args, "-vf", vf, "-c:v", "libx264", "-preset", "veryfast", "-crf", "18", "-pix_fmt", "yuv420p")
	if hasAudio {
		args = append(args, "-c:a", "aac", "-b:a", "160k")
	}
	args = append(args, "-muxdelay", "0", "-muxpreload", "0", "-f", "mpegts", out)
	st := time.Now()
	cmd := exec.Command(bxFFmpegPath(t), args...)
	var errBuf bytes.Buffer
	cmd.Stderr = &errBuf
	if err := cmd.Run(); err != nil {
		t.Fatalf("encode trim: %v %s", err, errBuf.String())
	}
	return time.Since(st)
}

// bxGoFrameCount 纯 Go 数 TS 里的帧（不调用 ffmpeg）。
func bxGoFrameCount(raw []byte) (slices, pes, sps int) {
	info := bxParseTS(raw)
	return info.SliceFrames, info.PESVideo, info.SPSCount
}

func bxExpFrameCheck(t *testing.T, c *bxFilmCorpus) {
	srcDir := bxDir(t, "srcA")
	outDir := bxOut(t, "exp2")
	// 选一段真实正片（2.9s）与一段广告（17.8s）都做
	// 从语料里动态挑：一段广告（候选块内）与一段正片（候选块外）
	adID, bodyID := 0, 0
	adDur, bodyDur := 0.0, 0.0
	blockSet := map[int]bool{}
	for _, blk := range bxCandidateBlocks(t, c) {
		for i := blk[0]; i <= blk[1]; i++ {
			blockSet[c.Segs[i].Idx] = true
		}
	}
	for _, s := range c.Segs {
		if s.File == "" {
			continue
		}
		if blockSet[s.Idx] {
			if s.Dur > adDur {
				adID, adDur = s.Idx, s.Dur
			}
		} else if s.Dur > bodyDur {
			bodyID, bodyDur = s.Idx, s.Dur
		}
	}
	cases := []struct {
		name  string
		segID int
	}{
		{fmt.Sprintf("正片段%d", bodyID), bodyID},
		{fmt.Sprintf("广告段%d", adID), adID},
	}
	type row struct {
		Case       string  `json:"case"`
		Truth      int     `json:"truth_frames"`
		CountFrame int     `json:"count_frames"`
		CountFrameMs float64 `json:"count_frames_ms"`
		CountPkt   int     `json:"count_packets"`
		CountPktMs float64 `json:"count_packets_ms"`
		GoSlice    int     `json:"go_slice_frames"`
		GoPES      int     `json:"go_pes"`
		GoMs       float64 `json:"go_ms"`
		EncodeMs   float64 `json:"encode_ms"`
		Bytes      int     `json:"out_bytes"`
	}
	rows := []row{}

	for _, cs := range cases {
		si := bxSegIndexByID(c, cs.segID)
		if si < 0 {
			t.Logf("跳过 %s：语料里没有", cs.name)
			continue
		}
		in := filepath.Join(srcDir, c.Segs[si].File)
		fps := 25.0
		keep := int(c.Segs[si].Dur * fps)
		if keep > 300 {
			keep = 300
		}
		// --- 正确产物
		out := filepath.Join(outDir, fmt.Sprintf("trim_%d_ok.ts", cs.segID))
		encMs := bxEncodeTrim(t, in, out, 0, keep, true)
		cf, cfMs, err := bxProbeCount(t, out, "frames")
		if err != nil {
			t.Fatalf("count_frames: %v", err)
		}
		cp, cpMs, err := bxProbeCount(t, out, "packets")
		if err != nil {
			t.Fatalf("count_packets: %v", err)
		}
		raw := mustRead(t, out)
		gs := time.Now()
		sl, pes, sps := bxGoFrameCount(raw)
		goMs := ms(time.Since(gs))
		rows = append(rows, row{Case: cs.name + "/正确", Truth: keep, CountFrame: cf, CountFrameMs: ms(cfMs),
			CountPkt: cp, CountPktMs: ms(cpMs), GoSlice: sl, GoPES: pes, GoMs: goMs, EncodeMs: ms(encMs),
			Bytes: len(raw)})
		t.Logf("%s 正确产物：期望 %d / count_frames=%d(%.0fms) / count_packets=%d(%.0fms) / Go切片=%d(%.1fms) PES=%d SPS=%d",
			cs.name, keep, cf, ms(cfMs), cp, ms(cpMs), sl, goMs, pes, sps)

		// --- 错误产物 1：多 3 帧（编码参数与实际不符）
		out3 := filepath.Join(outDir, fmt.Sprintf("trim_%d_plus3.ts", cs.segID))
		bxEncodeTrim(t, in, out3, 0, keep+3, true)
		cf3, _, _ := bxProbeCount(t, out3, "frames")
		cp3, _, _ := bxProbeCount(t, out3, "packets")
		sl3, pes3, _ := bxGoFrameCount(mustRead(t, out3))
		t.Logf("%s +3帧错误：count_frames=%d count_packets=%d Go切片=%d PES=%d → 判定 %v/%v/%v",
			cs.name, cf3, cp3, sl3, pes3, cf3 != keep, cp3 != keep, sl3 != keep)
		rows = append(rows, row{Case: cs.name + "/偏+3帧", Truth: keep, CountFrame: cf3, CountPkt: cp3,
			GoSlice: sl3, GoPES: pes3})

		// --- 错误产物 2：文件被截断（模拟写盘不完整）
		cut := filepath.Join(outDir, fmt.Sprintf("trim_%d_trunc.ts", cs.segID))
		truncRaw := raw[:len(raw)*9/10]
		_ = os.WriteFile(cut, truncRaw, 0644)
		cf4, _, err4 := bxProbeCount(t, cut, "frames")
		cp4, _, _ := bxProbeCount(t, cut, "packets")
		sl4, pes4, _ := bxGoFrameCount(truncRaw)
		if err4 != nil {
			t.Logf("%s 截断：count_frames 报错（也算抓到）: %v", cs.name, err4)
		}
		t.Logf("%s 截断 10%%：count_frames=%d count_packets=%d Go切片=%d PES=%d → 判定 %v/%v/%v",
			cs.name, cf4, cp4, sl4, pes4, cf4 != keep, cp4 != keep, sl4 != keep)
		rows = append(rows, row{Case: cs.name + "/截断10%", Truth: keep, CountFrame: cf4, CountPkt: cp4,
			GoSlice: sl4, GoPES: pes4})

		// --- 错误产物 3：请求区间超出源长度（源片不够长/参数算错）
		out5 := filepath.Join(outDir, fmt.Sprintf("trim_%d_over.ts", cs.segID))
		bxEncodeTrim(t, in, out5, 0, keep+50, true)
		cf5, _, _ := bxProbeCount(t, out5, "frames")
		cp5, _, _ := bxProbeCount(t, out5, "packets")
		sl5, pes5, _ := bxGoFrameCount(mustRead(t, out5))
		t.Logf("%s 超长(%d)：count_frames=%d count_packets=%d Go切片=%d PES=%d → 判定 %v/%v/%v",
			cs.name, keep+50, cf5, cp5, sl5, pes5, cf5 != keep, cp5 != keep, sl5 != keep)
		rows = append(rows, row{Case: cs.name + "/超长+50", Truth: keep, CountFrame: cf5, CountPkt: cp5,
			GoSlice: sl5, GoPES: pes5})
	}
	bxWriteJSON(t, filepath.Join(outDir, "frame_check.json"), rows)

	// 顺带测「Go 数帧」在原始源段上的准确率（与 ffprobe -count_frames 对齐）
	agree, total := 0, 0
	for _, blk := range bxCandidateBlocks(t, c) {
		for i := blk[0]; i <= blk[1]; i++ {
			s := c.Segs[i]
			path := filepath.Join(srcDir, s.File)
			cf, _, err := bxProbeCount(t, path, "frames")
			if err != nil {
				continue
			}
			sl, _, _ := bxGoFrameCount(bxReadFile(t, srcDir, s.File))
			total++
			if cf == sl {
				agree++
			} else {
				t.Logf("段 %d 帧数不一致：ffprobe=%d Go切片=%d", s.Idx, cf, sl)
			}
		}
	}
	t.Logf("源段上 Go 数帧与 ffprobe -count_frames 一致：%d/%d", agree, total)
	_ = sort.Ints
}

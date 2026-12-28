package core

// S4 证据实验（只在 S4 代码在位时编译）：
//   1. Go 数帧 vs ffprobe -count_frames 的逐段一致性（源段 + 真实裁剪产物）；
//   2. 三类错误的**真注入**（tpad +3 帧 / 字节截断 10% / 超长 +50）+ HEVC 段 + 非 H.264/HEVC 编码；
//   3. PMT stream_type 分派与 fallback 标注（HEVC 走 ffprobe，不靠「数出 0」）。
//
//	go test ./internal/core -run 'TestS4CountParity|TestS4FaultInjection' -v -timeout 1800s
//	产物：docs/range-clean/bench/s4/<QCB_S4_LABEL>/

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// s4Input 一个待数帧的输入。
type s4Input struct {
	Name string
	Path string
	Kind string // source / product / hevc / other
}

// s4CountRow 一行数帧对照：Go（ts 位）与 ffprobe 各数一次，再看生产入口的分派结果。
func s4CountRow(t *testing.T, in s4Input) map[string]any {
	t.Helper()
	raw, err := os.ReadFile(in.Path)
	if err != nil {
		t.Fatalf("读 %s: %v", in.Path, err)
	}
	st := time.Now()
	goFrames, goCodec, goReason := countFramesGo(raw)
	goMs := float64(time.Since(st).Microseconds()) / 1000
	st = time.Now()
	fpFrames, fpErr := probeFrameCount(in.Path)
	fpMs := float64(time.Since(st).Microseconds()) / 1000
	st = time.Now()
	fast, fastErr := probeFrameCountFast(in.Path)
	fastMs := float64(time.Since(st).Microseconds()) / 1000
	return map[string]any{
		"name": in.Name, "kind": in.Kind, "bytes": len(raw),
		"codec": goCodec, "go_reason": goReason,
		"go_frames": goFrames, "go_ms": round3(goMs),
		"ffprobe_frames": fpFrames, "ffprobe_ms": round3(fpMs), "ffprobe_err": errStr(fpErr),
		"fast_frames": fast.Frames, "fast_source": fast.Source, "fast_reason": fast.Reason,
		"fast_ms": round3(fastMs), "fast_err": errStr(fastErr),
		"agree": goReason != "" || goFrames == fpFrames,
	}
}

// TestS4CountParity Go 数帧与 ffprobe -count_frames 的逐段对照。
func TestS4CountParity(t *testing.T) {
	label := s4EnvStr("QCB_S4_LABEL", "run")
	c := bxLoadCorpus(t, "A")
	srcDir := bxDir(t, "srcA")
	root := bxRoot(t)
	inputs := []s4Input{}
	// 16 个候选段（片源 A 的 3 个候选块）
	segs := make([]Segment, len(c.Segs))
	for i, s := range c.Segs {
		segs[i] = Segment{Idx: s.Idx, Dur: s.Dur, Disc: s.Disc, Name: s.URL}
	}
	for _, blk := range shortDiscBlocks(segs, rangeMaxBlockSec) {
		for i := blk.Start; i <= blk.End && i < len(segs); i++ {
			idx := segs[i].Idx
			si := bxSegIndexByID(c, idx)
			if si < 0 || c.Segs[si].File == "" {
				continue
			}
			inputs = append(inputs, s4Input{
				Name: fmt.Sprintf("src_seg%04d", idx),
				Path: filepath.Join(srcDir, c.Segs[si].File), Kind: "source",
			})
		}
	}
	// r1 重建的真注入产物（+3 真、+50、截断、HEVC 样本）
	for _, n := range []string{"trim_150_ok", "trim_150_plus3real", "trim_150_over", "trim_150_trunc",
		"trim_284_ok", "trim_284_plus3real", "trim_284_over", "trim_284_trunc", "hevc_284"} {
		pth := filepath.Join(root, "docs", "range-clean", "verify", "r1", "exp2", "products", n+".ts")
		if _, err := os.Stat(pth); err != nil {
			continue
		}
		kind := "product"
		if strings.HasPrefix(n, "hevc") {
			kind = "hevc"
		}
		inputs = append(inputs, s4Input{Name: n, Path: pth, Kind: kind})
	}
	// 原始（可疑）产物：报告 §5 里那两个空跑用例
	for _, n := range []string{"trim_150_ok", "trim_284_ok", "trim_284_plus3", "trim_284_over"} {
		pth := filepath.Join(root, "docs", "range-clean", "bench", "exp2", n+".ts")
		if _, err := os.Stat(pth); err != nil {
			continue
		}
		inputs = append(inputs, s4Input{Name: "exp2_" + n, Path: pth, Kind: "product"})
	}

	rows := []map[string]any{}
	agree, disagree := 0, 0
	for _, in := range inputs {
		row := s4CountRow(t, in)
		rows = append(rows, row)
		if row["go_reason"] == "" {
			if row["agree"].(bool) {
				agree++
			} else {
				disagree++
				t.Errorf("%s: Go %v != ffprobe %v", in.Name, row["go_frames"], row["ffprobe_frames"])
			}
		}
		t.Logf("%-22s %-8s %8dB codec=%-6v go=%6v(%.2fms) ffprobe=%6v(%.1fms) fast=%v/%v %.2fms",
			in.Name, in.Kind, row["bytes"], row["codec"], row["go_frames"], row["go_ms"],
			row["ffprobe_frames"], row["ffprobe_ms"], row["fast_source"], row["fast_reason"], row["fast_ms"])
	}
	// 只统计「Go 真的数了」的样本（H.264）
	total := 0
	for _, row := range rows {
		if row["go_reason"] == "" {
			total++
		}
	}
	bxWriteJSON(t, filepath.Join(bxOut(t, "s4", label), "parity.json"), map[string]any{
		"label": label, "rows": rows, "go_counted": total, "agree": agree, "disagree": disagree,
	})
	t.Logf("[%s] Go 数帧样本 %d 个，与 ffprobe 一致 %d、不一致 %d", label, total, agree, disagree)
}

// s4Encode 复刻生产编码参数（与 range_media.go 的 MaterializeSegmentTrim 同一条命令行），
// extraVF 追加在 trim/setpts 之后，用于 tpad 注入。
func s4Encode(t *testing.T, in, out string, startFrame, endFrame int, extraVF string, codec string) {
	t.Helper()
	vf := fmt.Sprintf("trim=start_frame=%d:end_frame=%d,setpts=PTS-STARTPTS", startFrame, endFrame)
	if extraVF != "" {
		vf += "," + extraVF
	}
	args := []string{"-hide_banner", "-y", "-v", "error", "-i", in, "-map", "0:v:0", "-an", "-vf", vf}
	if codec == "mpeg2" {
		args = append(args, "-c:v", "mpeg2video", "-b:v", "4M")
	} else {
		args = append(args, "-c:v", "libx264", "-preset", "veryfast", "-crf", "18", "-pix_fmt", "yuv420p")
	}
	args = append(args, "-muxdelay", "0", "-muxpreload", "0", "-f", "mpegts", out)
	cmd := exec.Command(bxFFmpegPath(t), args...)
	var errBuf bytes.Buffer
	cmd.Stderr = &errBuf
	if err := cmd.Run(); err != nil {
		t.Fatalf("encode %s: %v %s", filepath.Base(out), err, errBuf.String())
	}
}

// s4Truncate 把文件按字节截到 keep 比例（模拟「产物被截断」）。
func s4Truncate(t *testing.T, in, out string, keep float64) {
	t.Helper()
	b, err := os.ReadFile(in)
	if err != nil {
		t.Fatalf("读 %s: %v", in, err)
	}
	n := int(float64(len(b)) * keep)
	if err := os.WriteFile(out, b[:n], 0644); err != nil {
		t.Fatalf("写 %s: %v", out, err)
	}
}

// s4Verdict 复刻生产判定：帧数 != 期望 → 拒产。
func s4Verdict(frames, expected int, err error) string {
	if err != nil {
		return "reject(err)"
	}
	if frames != expected {
		return "reject(mismatch)"
	}
	return "pass"
}

// TestS4FaultInjection 三类错误的真注入 + HEVC/非 H.264 编码的 fail-closed。
func TestS4FaultInjection(t *testing.T) {
	label := s4EnvStr("QCB_S4_LABEL", "run")
	c := bxLoadCorpus(t, "A")
	srcDir := bxDir(t, "srcA")
	work := bxDir(t, "s4inj")
	outDir := bxOut(t, "s4", label)

	srcOf := func(idx int) string {
		si := bxSegIndexByID(c, idx)
		if si < 0 {
			t.Fatalf("语料缺少段 %d", idx)
		}
		return filepath.Join(srcDir, c.Segs[si].File)
	}
	seg150, seg284 := srcOf(150), srcOf(284)

	type inj struct {
		name     string
		path     string
		expected int
		note     string
	}
	rows := []inj{}

	// ---- 基线：真产物，帧数应等于期望
	base150 := filepath.Join(work, "inj_150_ok.ts")
	s4Encode(t, seg150, base150, 100, 400, "", "h264")
	rows = append(rows, inj{"基线 seg150 100..400", base150, 300, "正常产物，应通过"})

	base284 := filepath.Join(work, "inj_284_ok.ts")
	s4Encode(t, seg284, base284, 0, 100, "", "h264")
	rows = append(rows, inj{"基线 seg284 0..100", base284, 100, "正常产物，应通过"})

	// ---- 错误①：+3 帧（tpad 克隆尾部帧 0.12s = 3 帧 @25fps）
	p3 := filepath.Join(work, "inj_284_plus3.ts")
	s4Encode(t, seg284, p3, 0, 100, "tpad=stop_mode=clone:stop_duration=0.12", "h264")
	rows = append(rows, inj{"错误① +3 帧（tpad 真注入）", p3, 100, "应拒：实际 103 != 100"})

	// ---- 错误②：产物字节截断 10%
	tr := filepath.Join(work, "inj_284_trunc10.ts")
	s4Truncate(t, base284, tr, 0.90)
	rows = append(rows, inj{"错误② 截断 10%", tr, 100, "应拒：帧数不足"})

	// ---- 错误③：超长 +50（广告段 150 源 445 帧 → 期望 350，再 tpad 加 50 帧）
	over := filepath.Join(work, "inj_150_over50.ts")
	s4Encode(t, seg150, over, 0, 350, "tpad=stop_mode=clone:stop_duration=2.0", "h264")
	rows = append(rows, inj{"错误③ 超长 +50 帧（tpad 真注入）", over, 350, "应拒：实际 400 != 350"})

	// ---- 错误③的对照：同一区间不注入 → 正常 350 帧（证明 +50 必须真注入才有意义）
	ok350 := filepath.Join(work, "inj_150_350_ok.ts")
	s4Encode(t, seg150, ok350, 0, 350, "", "h264")
	rows = append(rows, inj{"对照 seg150 0..350 不注入", ok350, 350, "应通过（说明 +50 用例必须真注入）"})

	// ---- HEVC 段：PMT 0x24 → ffprobe 兜底（不是「数出 0 再兜底」）
	hevc := filepath.Join(bxRoot(t), "docs", "range-clean", "verify", "r1", "exp2", "products", "hevc_284.ts")
	rows = append(rows, inj{"HEVC 段（PMT 0x24）", hevc, 157, "应通过：fallback=hevc + ffprobe 157"})

	// ---- 非 H.264/HEVC 编码（mpeg2）：Go 明确不认，交给 ffprobe
	mp := filepath.Join(work, "inj_284_mpeg2.ts")
	s4Encode(t, seg284, mp, 0, 100, "", "mpeg2")
	rows = append(rows, inj{"MPEG-2 编码（stream_type 0x02）", mp, 100, "兜底 codec:mpeg2，帧数取 ffprobe"})

	// ---- 非 H.264/HEVC 编码 + 帧数不足：兜底也要能拒（fail-closed 不能因为换了编码就放行）
	mpt := filepath.Join(work, "inj_284_mpeg2_trunc10.ts")
	s4Truncate(t, mp, mpt, 0.90)
	rows = append(rows, inj{"MPEG-2 + 截断 10%", mpt, 100, "应拒：兜底 ffprobe 帧数不足"})

	// ---- fail-closed：既不是 TS 也解析不出帧数
	garbage := filepath.Join(work, "inj_garbage.bin")
	if err := os.WriteFile(garbage, []byte{0x00, 0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07}, 0644); err != nil {
		t.Fatalf("写 garbage: %v", err)
	}
	rows = append(rows, inj{"不可解析输入（8 字节垃圾）", garbage, 100, "应拒：两种方法都拿不到帧数 → err"})

	out := []map[string]any{}
	for _, in := range rows {
		raw, _ := os.ReadFile(in.path)
		goFrames, goCodec, goReason := countFramesGo(raw)
		st := time.Now()
		fast, fastErr := probeFrameCountFast(in.path)
		fastMs := float64(time.Since(st).Microseconds()) / 1000
		verdict := s4Verdict(fast.Frames, in.expected, fastErr)
		row := map[string]any{
			"case": in.name, "note": in.note, "expected": in.expected,
			"bytes": len(raw), "codec": goCodec, "go_reason": goReason, "go_frames": goFrames,
			"ffprobe_frames": func() int {
				n, _ := probeFrameCount(in.path)
				return n
			}(),
			"fast_frames": fast.Frames, "fast_source": fast.Source, "fast_reason": fast.Reason,
			"fast_ms": round3(fastMs), "err": errStr(fastErr), "verdict": verdict,
		}
		out = append(out, row)
		t.Logf("%-34s 期望=%4d go=%4v(%-10v) ffprobe=%4v fast=%4v/%-12v → %s",
			in.name, in.expected, row["go_frames"], orDash(goReason), row["ffprobe_frames"],
			row["fast_frames"], orDash(fast.Reason), verdict)
	}
	bxWriteJSON(t, filepath.Join(outDir, "injections.json"), map[string]any{
		"label": label, "rows": out,
	})
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

var _ = json.Marshal

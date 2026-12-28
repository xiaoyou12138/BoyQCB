package core

// S4：裁剪产物的帧数校验从「ffprobe -count_frames」改成「直接数 TS 里的访问单元」。
//
// 动因：首播冷路径上 `-count_frames` 必须整段解码才能给出帧数（实测 141–1408ms，
// 报告里的中位 795ms），而这台机器 4 个裁剪段串起来就接近 3–5s。帧数其实躺在码流里：
// H.264 数 first_mb_in_slice==0 的 slice、HEVC 数 first_slice_segment_in_pic_flag==1 的 slice
// （都在 ts_probe.go 里，S2 已经用它给候选块算逐段帧数，16/16 与 ffprobe 一致）。
//
// 分派规则（按 PMT 的 stream_type 判，**不是**「数出 0 再兜底」——0 也可能是真空段）：
//   - stream_type 0x1B（H.264）→ Go 数帧；
//   - stream_type 0x24（HEVC）/ 其他编码 / PMT 缺失 / 解析失败 / 数出 0 → ffprobe 兜底，
//     trace span 里记 `fallback=hevc|codec:xx|no-pmt|parse|zero`；
//   - 文件过大（> frameCountMaxBytes）不整块读入内存，直接 ffprobe。
//
// fail-closed 不变：Go 与 ffprobe 都没给出帧数时返回错误，调用方按「帧数校验失败」拒产。

import (
	"os"
)

// frameCountMaxBytes 是走 Go 数帧的输入上限（裁剪产物通常 2–10MB，超过这个量级说明
// 输入异常，交给 ffprobe 避免一次性占内存）。
const frameCountMaxBytes = 64 << 20

// frameCountResult 是一次帧数校验的结果与来源。
type frameCountResult struct {
	Frames int    // 数出来的帧数（兜底失败时为 0）
	Codec  string // Go 侧从 PMT 读到的编码：h264 / hevc / mpeg2 / ""（未知）
	Source string // "go" 或 "ffprobe"
	Reason string // 走兜底的原因（Source=go 时为空）：hevc / codec:xx / no-pmt / parse / zero / too-large / open
}

// countFramesGo 用 TS 字节数帧。reason 为空表示结果可用；非空表示必须交给 ffprobe。
func countFramesGo(raw []byte) (frames int, codec, reason string) {
	pr := probeTSStream(raw)
	if pr == nil {
		return 0, "", "parse"
	}
	if pr.Err != "" {
		return 0, pr.Codec, "parse"
	}
	switch pr.Codec {
	case "h264":
		if pr.Frames <= 0 {
			// 一个 slice 都没数到：可能是真空段，也可能不是我们认识的 H.264 封装。
			// 不在这里判失败，交给 ffprobe 给出权威帧数。
			return 0, pr.Codec, "zero"
		}
		return pr.Frames, pr.Codec, ""
	case "hevc":
		// HEVC 明确不走 Go 口径：本步只把 H.264 切到 Go 数帧，HEVC 保持 ffprobe 权威。
		return 0, pr.Codec, "hevc"
	case "":
		return 0, "", "no-pmt"
	default:
		return 0, pr.Codec, "codec:" + pr.Codec
	}
}

// probeFrameCountFast 数一个裁剪产物的帧数：H.264 走 Go，其余走 ffprobe 兜底。
// 返回的 err 只表示「两种方法都拿不到帧数」，调用方据此拒产（fail-closed）。
func probeFrameCountFast(path string) (frameCountResult, error) {
	st, err := os.Stat(path)
	if err == nil && st.Size() > frameCountMaxBytes {
		n, ferr := probeFrameCount(path)
		return frameCountResult{Frames: n, Source: "ffprobe", Reason: "too-large"}, ferr
	}
	raw, rerr := os.ReadFile(path)
	if rerr != nil {
		n, ferr := probeFrameCount(path)
		return frameCountResult{Frames: n, Source: "ffprobe", Reason: "open"}, ferr
	}
	if frames, codec, reason := countFramesGo(raw); reason == "" {
		return frameCountResult{Frames: frames, Codec: codec, Source: "go"}, nil
	} else {
		n, ferr := probeFrameCount(path)
		return frameCountResult{Frames: n, Codec: codec, Source: "ffprobe", Reason: reason}, ferr
	}
}

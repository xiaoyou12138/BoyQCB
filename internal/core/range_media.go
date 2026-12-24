package core

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// 单段裁剪转码是 CPU 密集型操作；同一缓存目标并发请求只转一次。
var trimBuildLocks sync.Map

// MaterializeSegmentTrim 抓取源 TS，按保留帧区间重编码并写入缓存，返回可 Range 读取的文件路径。
// 首次调用是冷路径；后续同源 URL + 帧区间 + 编码版本直接复用磁盘缓存。
func (p *Parser) MaterializeSegmentTrim(trim SegmentTrim, cacheSubdir string) (string, error) {
	if p == nil || p.Cache == nil {
		return "", fmt.Errorf("缓存不可用")
	}
	if trim.EndFrame <= trim.StartFrame || trim.StartFrame < 0 || trim.FPS <= 0 || trim.SourceURL == "" {
		return "", fmt.Errorf("无效的裁剪区间")
	}
	outPath := TrimCachePath(p.Cache.Dir, cacheSubdir, trim)
	if st, err := os.Stat(outPath); err == nil && st.Size() > 0 {
		return outPath, nil
	}
	lockV, _ := trimBuildLocks.LoadOrStore(outPath, &sync.Mutex{})
	mu := lockV.(*sync.Mutex)
	mu.Lock()
	defer mu.Unlock()
	if st, err := os.Stat(outPath); err == nil && st.Size() > 0 {
		return outPath, nil
	}
	if err := os.MkdirAll(filepath.Dir(outPath), 0755); err != nil {
		return "", err
	}
	raw, err := fetchTSResource(p.Client, trim.SourceURL, p.UA, 160<<20)
	if err != nil {
		return "", fmt.Errorf("抓取源 TS: %w", err)
	}
	in, err := os.CreateTemp("", "qcb-trim-src-*.ts")
	if err != nil {
		return "", err
	}
	inPath := in.Name()
	if _, err = in.Write(raw); err == nil {
		err = in.Close()
	} else {
		_ = in.Close()
	}
	if err != nil {
		_ = os.Remove(inPath)
		return "", err
	}
	defer os.Remove(inPath)

	vStart, aStart, hasAudio, fps, err := probeTrimSource(inPath)
	if err != nil {
		return "", err
	}
	if trim.FPS > 0 && math.Abs(fps-trim.FPS) > 0.02 {
		return "", fmt.Errorf("源帧率变化: 期望 %.3f，实际 %.3f", trim.FPS, fps)
	}
	keepFrames := trim.EndFrame - trim.StartFrame
	desiredStartRaw := vStart + float64(trim.StartFrame)/fps
	desiredEndRaw := vStart + float64(trim.EndFrame)/fps
	vf := fmt.Sprintf("trim=start_frame=%d:end_frame=%d,setpts=PTS-STARTPTS", trim.StartFrame, trim.EndFrame)

	args := []string{"-hide_banner", "-y", "-v", "error", "-i", inPath, "-map", "0:v:0"}
	if hasAudio {
		args = append(args, "-map", "0:a:0")
	}
	args = append(args, "-vf", vf)
	if hasAudio {
		// atrim 的 start 需多退 1024 个采样以抵消 AAC 编码器前置延迟；否则成片音画会晚约 23ms。
		normStart := desiredStartRaw - aStart + 1024.0/44100.0
		normEnd := desiredEndRaw - aStart
		if normStart < 0 {
			normStart = 0
		}
		if normEnd > normStart+0.001 {
			af := fmt.Sprintf("asetpts=PTS-STARTPTS,atrim=start=%.6f:end=%.6f,asetpts=PTS-STARTPTS", normStart, normEnd)
			args = append(args, "-af", af)
		}
	}
	args = append(args, "-c:v", "libx264", "-preset", "veryfast", "-crf", "18", "-pix_fmt", "yuv420p")
	if hasAudio {
		args = append(args, "-c:a", "aac", "-b:a", "160k")
	}
	args = append(args, "-muxdelay", "0", "-muxpreload", "0", "-f", "mpegts")
	tmpOut := outPath + fmt.Sprintf(".tmp-%d", os.Getpid())
	args = append(args, tmpOut)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "ffmpeg", args...)
	if out, err := cmd.CombinedOutput(); err != nil {
		_ = os.Remove(tmpOut)
		return "", fmt.Errorf("ffmpeg 重编码失败: %v %s", err, strings.TrimSpace(string(out)))
	}
	gotFrames, err := probeFrameCount(tmpOut)
	if err != nil || gotFrames != keepFrames {
		_ = os.Remove(tmpOut)
		return "", fmt.Errorf("裁剪结果帧数校验失败: 期望 %d，实际 %d (%v)", keepFrames, gotFrames, err)
	}
	if st, err := os.Stat(tmpOut); err != nil || st.Size() == 0 {
		_ = os.Remove(tmpOut)
		return "", fmt.Errorf("裁剪结果为空")
	}
	if err := os.Rename(tmpOut, outPath); err != nil {
		_ = os.Remove(tmpOut)
		return "", err
	}
	return outPath, nil
}

func probeTrimSource(path string) (vStart, aStart float64, hasAudio bool, fps float64, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "ffprobe", "-v", "error", "-select_streams", "v:0",
		"-show_entries", "stream=start_time,r_frame_rate,avg_frame_rate", "-of", "json", path).Output()
	if err != nil {
		return 0, 0, false, 0, fmt.Errorf("ffprobe 视频失败: %v", err)
	}
	var vj struct {
		Streams []struct {
			Start string `json:"start_time"`
			Avg   string `json:"avg_frame_rate"`
			R     string `json:"r_frame_rate"`
		} `json:"streams"`
	}
	if json.Unmarshal(out, &vj) != nil || len(vj.Streams) == 0 {
		return 0, 0, false, 0, fmt.Errorf("未找到视频流")
	}
	vStart, _ = strconv.ParseFloat(vj.Streams[0].Start, 64)
	fps, _ = strconv.ParseFloat(vj.Streams[0].Avg, 64)
	if fps <= 0 {
		fps = parseRational(vj.Streams[0].Avg)
	}
	if fps <= 0 {
		fps = parseRational(vj.Streams[0].R)
	}
	if fps <= 0 {
		return 0, 0, false, 0, fmt.Errorf("无法确定源帧率")
	}
	aOut, aErr := exec.CommandContext(ctx, "ffprobe", "-v", "error", "-select_streams", "a:0",
		"-show_entries", "stream=start_time", "-of", "json", path).Output()
	if aErr == nil {
		var aj struct {
			Streams []struct {
				Start string `json:"start_time"`
			} `json:"streams"`
		}
		if json.Unmarshal(aOut, &aj) == nil && len(aj.Streams) > 0 {
			aStart, _ = strconv.ParseFloat(aj.Streams[0].Start, 64)
			hasAudio = true
		}
	}
	return vStart, aStart, hasAudio, fps, nil
}

func probeFrameCount(path string) (int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "ffprobe", "-v", "error", "-select_streams", "v:0",
		"-count_frames", "-show_entries", "stream=nb_read_frames", "-of", "default=nw=1:nk=1", path).Output()
	if err != nil {
		return 0, err
	}
	s := strings.TrimSpace(strings.Split(string(out), "\n")[0])
	return strconv.Atoi(s)
}

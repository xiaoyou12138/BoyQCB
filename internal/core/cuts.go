package core

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

var (
	ptsTimeRe    = regexp.MustCompile(`pts_time:([0-9]+(?:\.[0-9]+)?)`)
	sceneScoreRe = regexp.MustCompile(`lavfi\.scene_score=([0-9]+(?:\.[0-9]+)?)`)
)

// DetectShotCuts 用 ffmpeg 的场景切换检测找出片段内的候选切点（秒，相对该段第一帧）。
// 返回的列表始终包含 0 与 dur，供测试页做“选择式”段内区间边界。
// 这只是辅助定位：广告与正片的硬切通常会被检出，但快切/渐变素材可能遗漏。
func DetectShotCuts(ts []byte, dur float64) ([]float64, error) {
	tmp, err := os.CreateTemp("", "qcb-cuts-*.ts")
	if err != nil {
		return nil, err
	}
	name := tmp.Name()
	if _, err = tmp.Write(ts); err == nil {
		err = tmp.Close()
	} else {
		_ = tmp.Close()
	}
	if err != nil {
		_ = os.Remove(name)
		return nil, err
	}
	defer os.Remove(name)
	return DetectShotCutsFile(name, dur)
}

// DetectShotCutsFile 同 DetectShotCuts，但输入为本地文件。
func DetectShotCutsFile(path string, dur float64) ([]float64, error) {
	if path == "" {
		return nil, fmt.Errorf("缺少输入文件")
	}
	if dur <= 0 {
		return nil, fmt.Errorf("片段时长无效")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "ffmpeg", "-hide_banner", "-v", "info", "-i", path, "-an",
		"-vf", "select='gt(scene,0.25)',showinfo", "-vsync", "0", "-f", "null", "-")
	cmd.Stdout = io.Discard
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	runErr := cmd.Run()
	times, _ := parseShowinfo(stderr.String())
	if len(times) == 0 && runErr != nil {
		tail := stderr.String()
		if len(tail) > 400 {
			tail = tail[len(tail)-400:]
		}
		return nil, fmt.Errorf("ffmpeg 切点分析失败: %v %s", runErr, strings.TrimSpace(tail))
	}
	cuts := make([]float64, 0, len(times)+2)
	cuts = append(cuts, 0)
	for _, t := range times {
		if t <= 0.02 || t >= dur-0.02 {
			continue
		}
		// 场景分数低于 0.25 的已被 select 过滤；保留全部命中点。
		if math.IsNaN(t) || math.IsInf(t, 0) {
			continue
		}
		cuts = append(cuts, round3(t))
	}
	cuts = append(cuts, round3(dur))
	sort.Float64s(cuts)
	out := cuts[:0]
	for _, t := range cuts {
		if t < 0 {
			t = 0
		}
		if t > dur {
			t = dur
		}
		if len(out) == 0 || t-out[len(out)-1] > 0.05 {
			out = append(out, t)
		}
	}
	// 端点必须存在（浮点取整后可能被去重掉）。
	if len(out) == 0 || out[0] != 0 {
		out = append([]float64{0}, out...)
	}
	if out[len(out)-1] < dur-0.001 {
		out = append(out, round3(dur))
	} else {
		out[len(out)-1] = round3(dur)
	}
	return out, nil
}

func parseShowinfo(s string) (times, scores []float64) {
	for _, line := range strings.Split(s, "\n") {
		if m := ptsTimeRe.FindStringSubmatch(line); m != nil {
			if v, err := strconv.ParseFloat(m[1], 64); err == nil {
				times = append(times, v)
			}
			continue
		}
		if m := sceneScoreRe.FindStringSubmatch(line); m != nil {
			if v, err := strconv.ParseFloat(m[1], 64); err == nil {
				scores = append(scores, v)
			}
		}
	}
	return times, scores
}

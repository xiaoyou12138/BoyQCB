package core

import (
	"fmt"
	"math"
	"os"
	"sort"
)

const (
	cutMinScore = 10.0 // 32x18 灰度帧平均绝对差阈值（0..255）
	cutMinSep   = 0.20 // 两个候选切点的最小间隔（秒）
	cutMaxCount = 14   // 最多返回多少个自动候选切点
)

// DetectShotCuts 返回片段内候选画面切点（秒，相对该段第一帧；最终项是片段声明时长）。
// 不再调用 ffmpeg 的 select(scene)/showinfo 滤镜（7.x 静态构建实测会 SIGSEGV），
// 而是只用 ffmpeg 把画面解码成 32×18 灰度帧，在 Go 里计算相邻帧平均绝对差并取局部峰。
// 返回值用于测试页“选择式”段内边界；切点只是辅助，最终边界请用看起点/看终点核对。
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

// DetectShotCutsFile 同 DetectShotCuts，但输入为本地 TS 文件。
func DetectShotCutsFile(path string, dur float64) ([]float64, error) {
	if path == "" {
		return nil, fmt.Errorf("缺少输入文件")
	}
	if dur <= 0 {
		return nil, fmt.Errorf("片段时长无效")
	}
	frames, count, fps, err := extractVideoFramesFile(path)
	if err != nil {
		return nil, fmt.Errorf("ffmpeg 解码失败: %w", err)
	}
	return detectCutsFromFrames(frames, count, fps, dur)
}

func detectCutsFromFrames(frames []byte, count int, fps, dur float64) ([]float64, error) {
	n := templateThumbW * templateThumbH
	if count < 2 || len(frames) != count*n || fps <= 0 || dur <= 0 {
		return nil, fmt.Errorf("视频帧数据无效")
	}
	diffs := make([]float64, count)
	for i := 1; i < count; i++ {
		sum := 0
		a, b := i*n, (i-1)*n
		for j := 0; j < n; j++ {
			d := int(frames[a+j]) - int(frames[b+j])
			if d < 0 {
				d = -d
			}
			sum += d
		}
		diffs[i] = float64(sum) / float64(n)
	}
	type peak struct {
		idx   int
		score float64
	}
	peaks := make([]peak, 0, 32)
	for i := 1; i < count-1; i++ {
		if diffs[i] >= cutMinScore && diffs[i] >= diffs[i-1] && diffs[i] > diffs[i+1] {
			// 局部峰：同一个硬切两侧相邻的帧差常同时很大，只保留较大的一侧。
			peaks = append(peaks, peak{idx: i, score: diffs[i]})
		}
	}
	sort.SliceStable(peaks, func(i, j int) bool {
		if peaks[i].score != peaks[j].score {
			return peaks[i].score > peaks[j].score
		}
		return peaks[i].idx < peaks[j].idx
	})
	selected := make([]int, 0, cutMaxCount)
	for _, p := range peaks {
		t := float64(p.idx) / fps
		if t <= 0.02 || t >= dur-0.02 {
			continue
		}
		if math.IsNaN(t) || math.IsInf(t, 0) {
			continue
		}
		near := false
		for _, idx := range selected {
			if math.Abs(t-float64(idx)/fps) < cutMinSep {
				near = true
				break
			}
		}
		if near {
			continue
		}
		selected = append(selected, p.idx)
		if len(selected) >= cutMaxCount {
			break
		}
	}
	cuts := make([]float64, 0, len(selected)+2)
	cuts = append(cuts, 0)
	for _, idx := range selected {
		cuts = append(cuts, round3(float64(idx)/fps))
	}
	cuts = append(cuts, round3(dur))
	sort.Float64s(cuts)
	out := cuts[:0]
	for _, t := range cuts {
		if len(out) == 0 || t-out[len(out)-1] > 0.05 {
			out = append(out, t)
		}
	}
	if out[0] != 0 {
		out = append([]float64{0}, out...)
	}
	if out[len(out)-1] < dur-0.001 {
		out = append(out, round3(dur))
	} else {
		out[len(out)-1] = round3(dur)
	}
	return out, nil
}

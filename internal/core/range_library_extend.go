package core

// range_library_extend.go：用「模板自身的全部帧」做边界延伸。
//
// 旧做法（extendIntervalDense）只能沿「模板时间轴」向外走：模板第 k 帧 ↔ 候选块 origin+k 帧。
// 但广告创意常被重新剪辑：同一支广告在不同片源里可能是「12.4s 完整版」「11s 版」「6.9s 版」……
// 于是模板末帧之后按时间轴滑动去匹配时，对不上就停——实测就是「多锚点把 11s 模板停在 11.44s，
// 而该片里同一支赌场素材还有 12.4s 版本」，于是残留约 1s 广告；52034 的 151 段则是反面：
// 模板 3s 片段在整段都是广告的段上只裁出 3s，其余被当成"保留"误留。
//
// 这里把「模板帧集合」当成一个无序的素材库：候选块里任何一帧，只要与模板里任意一帧
// 的灰度平均绝对差 ≤ extendThreshold，就认为是同一素材（广告），然后取连续段做边界。
// 只用已经验证过的模板帧做参考，不引入新假设；模板被正片污染时，其「正片帧」也会被当成素材库的一部分，
// 所以调用方仍用原来的「命中阈值」做兜底（命中需要多锚点一致），这里的延伸只在「命中之后」生效。
//
// 成本：候选帧数 × 模板帧数 × 576 字节的 MAD。一个 27s 块（675 帧）× 300 模板帧 ≈ 20 万次 MAD，
// 实测每个块约 30–60ms（在已有的 0.7s 解码 / 2s 下载之外可忽略）。

// libraryExtendFromHit 在「多锚点命中」的基础上，用模板全集把区间向两侧延伸到真正的内容边界。
// 返回新的 start/end（块内帧号，end 不含）以及是否发生了延伸。
// 素材库匹配阈值：模板帧与候选帧的灰度 MAD 上限（实测 8 会略欠、16 正好；
// 16 也让「同一素材的不同剪辑版本」能对上）。
const libraryExtendThreshold = 16.0

func libraryExtendFromHit(tpl *AdTemplate, frames []byte, frameCount int,
	blockFPS float64, hitStart, hitEnd int, hitThreshold float64) (int, int, bool) {
	if tpl == nil || frameCount <= 0 || blockFPS <= 0 || hitStart < 0 || hitEnd <= hitStart {
		return hitStart, hitEnd, false
	}
	w, h := tpl.Width, tpl.Height
	if w <= 0 || h <= 0 {
		w, h = templateThumbW, templateThumbH
	}
	n := w * h
	if hitThreshold <= 0 || hitThreshold > libraryExtendThreshold {
		hitThreshold = libraryExtendThreshold
	}
	// 模板帧集合：优先用逐帧密帧；老模板没有 Dense 时退回稀疏样本。
	refs := make([][]byte, 0, len(tpl.Dense)+len(tpl.Samples))
	for i := range tpl.Dense {
		if len(tpl.Dense[i].Thumb) == n {
			refs = append(refs, tpl.Dense[i].Thumb)
		}
	}
	if len(refs) == 0 {
		for i := range tpl.Samples {
			if len(tpl.Samples[i].Thumb) == n {
				refs = append(refs, tpl.Samples[i].Thumb)
			}
		}
	}
	if len(refs) == 0 || len(frames) < n {
		return hitStart, hitEnd, false
	}
	// 抽样模板帧：密帧多时每 2 帧取 1（实测与全量等价，成本减半）。
	step := 1
	if len(refs) > 160 {
		step = 2
	}
	refSub := make([][]byte, 0, len(refs)/step+1)
	for i := 0; i < len(refs); i += step {
		refSub = append(refSub, refs[i])
	}
	isAd := func(frame int) bool {
		if frame < 0 || frame >= frameCount {
			return false
		}
		off := frame * n
		best := 255.0
		for _, r := range refSub {
			sum := 0
			for i := 0; i < n; i++ {
				d := int(frames[off+i]) - int(r[i])
				if d < 0 {
					d = -d
				}
				sum += d
			}
			m := float64(sum) / float64(n)
			if m < best {
				best = m
				if best <= 3 {
					break
				}
			}
		}
		return best <= hitThreshold
	}
	// 先确认命中区间本身确实是素材帧（抽样 3 个点），否则不外推：防止模板被污染时乱扩。
	okPoints := 0
	for _, f := range []int{hitStart, (hitStart + hitEnd) / 2, hitEnd - 1} {
		if isAd(f) {
			okPoints++
		}
	}
	if okPoints < 2 {
		return hitStart, hitEnd, false
	}
	start, end := hitStart, hitEnd
	for start > 0 && isAd(start-1) {
		start--
	}
	for end < frameCount && isAd(end) {
		end++
	}
	return start, end, start != hitStart || end != hitEnd
}

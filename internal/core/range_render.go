package core

import (
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// CacheKeyForSite 为启用段内模板、或使用 cueblock 段内定界的站点生成带配置指纹的缓存键。
// 站点规则（尤其模板列表 / cue 配置 / 定界算法版本）改变后缓存自然失效，
// 不再返回旧规则生成的净化列表（否则升级后仍会拿到上一版裁错正片的旧列表）。
// 其他站点继续使用旧的链接 MD5 键，保持既有缓存兼容。
func CacheKeyForSite(link string, site *Site) string {
	if site == nil {
		return CacheKey(link)
	}
	cueblock := strings.EqualFold(site.EffDetectMode(), "cueblock")
	if len(site.AdTemplates) == 0 && !cueblock {
		return CacheKey(link)
	}
	// 只取会影响段内检测/净化的字段，避免仅改备注就使整片缓存失效。
	cfg := struct {
		ID              string
		CacheSubdir     string
		DetectMode      string
		Fingerprints    [][]float64
		Keep            [][]float64
		AdsHashes       []HashGroup
		AdTemplates     []AdTemplate
		CueSeconds      []float64
		CueWindow       float64
		CueMaxBlockSec  float64
		CueMaxBlockSegs int
	}{site.ID, site.CacheSubdir, site.DetectMode, site.AdsFPList(), site.KeepFPList(), site.AdsHashes,
		site.AdTemplates, site.CueSeconds, site.CueWindow, site.CueMaxBlockSec, site.CueMaxBlockSegs}
	b, _ := json.Marshal(cfg)
	ver := RangeCleanVersion
	if cueblock {
		// cueblock 的段内定界算法版本必须参与键：换了规则就应重算，不能复用旧列表。
		ver += "|" + CueSelfSupVersion
	}
	sum := md5.Sum([]byte(link + "|" + string(b) + "|" + ver))
	return hex.EncodeToString(sum[:]) + ".m3u8"
}

// CleanPlanFile 返回某份净化缓存的裁剪计划 sidecar 路径。
func CleanPlanFile(cacheDir, subdir, key string) string {
	key = strings.TrimSuffix(filepath.Base(key), ".m3u8")
	subdir = strings.Trim(strings.ReplaceAll(subdir, "\\", "/"), "/")
	if subdir == "" {
		return filepath.Join(cacheDir, key+".plan.json")
	}
	return filepath.Join(cacheDir, filepath.FromSlash(subdir), key+".plan.json")
}

// WriteCleanPlan 先写计划再让 m3u8 对外可见，避免播放器拿到没有 sidecar 的净化列表。
func (c *Cache) WriteCleanPlan(subdir, key string, plan *CleanPlan) error {
	if plan == nil {
		return nil
	}
	b, err := json.Marshal(plan)
	if err != nil {
		return err
	}
	subdir = strings.Trim(strings.ReplaceAll(subdir, "\\", "/"), "/\\")
	planKey := strings.TrimSuffix(key, ".m3u8") + ".plan.json"
	return c.Write(subdir, planKey, string(b))
}

// RenderCleanM3U8 在整段命中删除的基础上改写段内保留片段。
// tsPrefix 是本地媒体端点的 URL 前缀（最后以 "i=" 结尾）；为空时保留源 URL，
// 仅用于解析测试页展示——测试页会把实际播放地址全部换成自己的 token 代理。
//
// 规则：
//   - 只保留前缀/后缀的段写入缩短后的 #EXTINF 与本地媒体地址；
//   - 重编码片段时间戳从接近 0 开始，因此其后若原本没有 DISCONTINUITY，会补一行；
//   - 老整段删除仍完全复用 BuildClean，行为不变。
func RenderCleanM3U8(lines []string, segs []Segment, hits [][2]int, trims map[int]SegmentTrim, base, tsPrefix string) (string, int) {
	text, removed := BuildClean(lines, segs, hits, base)
	if len(trims) == 0 {
		return text, removed
	}
	hitSet := map[int]bool{}
	for _, h := range hits {
		for i := h[0]; i <= h[1]; i++ {
			hitSet[i] = true
		}
	}
	kept := make([]int, 0, len(segs))
	for _, sg := range segs {
		if !hitSet[sg.Idx] {
			kept = append(kept, sg.Idx)
		}
	}
	outLines := strings.Split(text, "\n")
	out := make([]string, 0, len(outLines)+8)
	nextSeg := 0
	lastWasTrimmed := false
	discSinceLastURI := true // 开头不需要在第一个片段前额外插 DISC
	for _, l := range outLines {
		t := strings.TrimSpace(l)
		if strings.HasPrefix(t, "#EXT-X-DISCONTINUITY") {
			discSinceLastURI = true
			out = append(out, l)
			continue
		}
		if strings.HasPrefix(t, "#EXTINF:") && nextSeg < len(kept) {
			idx := kept[nextSeg]
			tr, isTrim := trims[idx]
			if lastWasTrimmed && !discSinceLastURI {
				out = append(out, "#EXT-X-DISCONTINUITY")
				discSinceLastURI = true
			}
			if isTrim {
				l = "#EXTINF:" + strconv.FormatFloat(tr.Duration, 'f', 6, 64) + ","
			}
			out = append(out, l)
			continue
		}
		if t != "" && !strings.HasPrefix(t, "#") {
			if nextSeg >= len(kept) {
				out = append(out, l)
				continue
			}
			idx := kept[nextSeg]
			nextSeg++
			if tr, ok := trims[idx]; ok {
				if tsPrefix != "" {
					out = append(out, tsPrefix+strconv.Itoa(idx))
				} else {
					out = append(out, segmentURL(base, segs[idx-1].Name))
				}
				lastWasTrimmed = true
				discSinceLastURI = false
				_ = tr
				continue
			}
			out = append(out, l)
			lastWasTrimmed = false
			discSinceLastURI = false
			continue
		}
		out = append(out, l)
	}
	return strings.Join(out, "\n"), removed
}

// TrimCachePath 是单段裁剪 TS 的缓存路径（带片段级内容与编码版本哈希）。
func TrimCachePath(cacheDir, subdir string, trim SegmentTrim) string {
	sum := md5.Sum([]byte(TrimEncoderVersion + "|" + trim.SourceURL + "|" +
		strconv.Itoa(trim.StartFrame) + "|" + strconv.Itoa(trim.EndFrame) + "|" +
		strconv.FormatFloat(trim.FPS, 'f', 3, 64)))
	subdir = strings.Trim(strings.ReplaceAll(subdir, "\\", "/"), "/\\")
	if subdir == "" {
		subdir = "_"
	}
	return filepath.Join(cacheDir, filepath.FromSlash(subdir), "trims", hex.EncodeToString(sum[:])+".ts")
}

// ReadCleanPlan 读取 sidecar；不存在/坏数据返回 nil。
func ReadCleanPlan(cacheDir, subdir, key string) *CleanPlan {
	b, err := os.ReadFile(CleanPlanFile(cacheDir, subdir, key))
	if err != nil || len(b) == 0 {
		return nil
	}
	var p CleanPlan
	if json.Unmarshal(b, &p) != nil {
		return nil
	}
	return &p
}

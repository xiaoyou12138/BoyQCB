package core

// cue_library.go：站点级「广告素材帧库」（跨片复用）。
//
// 实测 svip.xgplay17 的广告素材是按「整套」跨片复用的：
//   - 52233 / 52234 / 53376 / 53627 四支片的广告帧逐帧一致（32×18 灰度 MAD 0.0–0.3）；
//   - 53551 / 53544 / 53095 属于另一套素材。
// 一支片里有两个插播位时，「跨插播位重复素材」自监督能确证哪些帧是广告（不依赖任何先验）；
// 把确证过的广告帧存进站点素材库；之后再遇到只有 1 个插播位的短片（<30 分钟、约 10 分钟处
// 只插一次广告），没有第二个插播位可对照，但可以把插播位内的帧与素材库逐帧比对：
// 与素材库一致的连续帧就是广告，其余帧是正片（宁留广告、不删正片）。
//
// 局限：素材库只认「见过」的素材。首支使用某套新素材的片必须靠两插播位自监督（或人工模板）
// 先确认一次；之后同素材的短片才能自动识别。素材库文件：cache/<站点子目录>/adlib.json。

import (
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

const (
	cueLibVersion      = 1
	cueLibMaxCreatives = 8   // 站点素材库最多保留几套素材
	cueLibMaxRefFrames = 640 // 单套素材最多参考帧数（原始素材 495–496 帧，留余量）
)

// cueLibCreative 一套广告素材（参考帧仓库：FrameCount 帧、每帧 32×18 灰度 576 字节）。
// Frames 是若干「连续片段」的拼接（自监督快路径只知道首段/末段的广告帧，缺中间段）；
// 匹配时按「任意一帧一致」判定，不要求连续完整。
type cueLibCreative struct {
	ID         string `json:"id"`
	FrameCount int    `json:"frame_count"`
	Frames     []byte `json:"frames"`
}

type cueLibFile struct {
	Version   int              `json:"version"`
	Creatives []cueLibCreative `json:"creatives"`
}

var (
	cueLibMu    sync.Mutex
	cueLibCache = map[string]*cueLibFile{}
)

func cueLibPath(cacheDir, subdir string) string {
	s := strings.Trim(strings.ReplaceAll(subdir, "\\", "/"), "/")
	if s == "" {
		return filepath.Join(cacheDir, "adlib.json")
	}
	return filepath.Join(cacheDir, filepath.FromSlash(s), "adlib.json")
}

// cueLibLoad 读取站点素材库（带进程内缓存；文件不存在/损坏返回 nil）。
func (p *Parser) cueLibLoad(subdir string) *cueLibFile {
	if p == nil || p.Cache == nil || strings.TrimSpace(subdir) == "" {
		return nil
	}
	path := cueLibPath(p.Cache.Dir, subdir)
	cueLibMu.Lock()
	defer cueLibMu.Unlock()
	if l, ok := cueLibCache[path]; ok {
		return l
	}
	b, err := os.ReadFile(path)
	if err != nil || len(b) == 0 {
		return nil
	}
	var f cueLibFile
	if json.Unmarshal(b, &f) != nil || f.Version != cueLibVersion || len(f.Creatives) == 0 {
		return nil
	}
	cueLibCache[path] = &f
	return &f
}

// cueLibOverlap 统计 fresh 的抽样帧有多大比例能在 existing 里找到近似帧（判「同一套素材」）。
func cueLibOverlap(existing, fresh []byte, n int) int {
	efc := len(existing) / n
	ffc := len(fresh) / n
	if efc == 0 || ffc == 0 {
		return 0
	}
	const samples = 16
	hit := 0
	for k := 0; k < samples; k++ {
		idx := 0
		if samples > 1 {
			idx = k * (ffc - 1) / (samples - 1)
		}
		f := fresh[idx*n : (idx+1)*n]
		if !cueTextured(f) {
			continue // 平坦帧不能作为判据
		}
		for j := 0; j < efc; j++ {
			if grayMeanAbsDiff(f, existing[j*n:(j+1)*n]) <= 4.0 {
				hit++
				break
			}
		}
	}
	return hit
}

// cueLibLearn 把一组已确证的广告帧（来自自监督）并入站点素材库。
// 同一套素材再次出现时只补缺（追加新帧，封顶 cueLibMaxRefFrames），不会重复建条目。
func (p *Parser) cueLibLearn(subdir string, frames [][]byte) {
	if p == nil || p.Cache == nil || strings.TrimSpace(subdir) == "" || len(frames) == 0 {
		return
	}
	n := cueTrimW * cueTrimH
	buf := make([]byte, 0, len(frames)*n)
	for _, f := range frames {
		if len(f) == n {
			buf = append(buf, f...)
		}
	}
	ffc := len(buf) / n
	if ffc < cueSSRunFrames {
		return
	}
	path := cueLibPath(p.Cache.Dir, subdir)
	cueLibMu.Lock()
	defer cueLibMu.Unlock()
	lib := cueLibCache[path]
	if lib == nil {
		if b, err := os.ReadFile(path); err == nil && len(b) > 0 {
			var f cueLibFile
			if json.Unmarshal(b, &f) == nil && f.Version == cueLibVersion {
				lib = &f
			}
		}
	}
	if lib == nil {
		lib = &cueLibFile{Version: cueLibVersion}
	}
	// 已有同一套素材？→ 合并补帧
	for i := range lib.Creatives {
		c := &lib.Creatives[i]
		if cueLibOverlap(c.Frames, buf, n) >= 4 {
			old := len(c.Frames) / n
			if old+ffc <= cueLibMaxRefFrames {
				c.Frames = append(c.Frames, buf...)
				c.FrameCount = len(c.Frames) / n
				cueLibCache[path] = lib
				p.cueLibSave(subdir, lib)
			}
			return
		}
	}
	if len(lib.Creatives) >= cueLibMaxCreatives {
		return
	}
	sum := md5.Sum(buf[:minInt(len(buf), 32*n)])
	lib.Creatives = append(lib.Creatives, cueLibCreative{
		ID:         "lib_" + hex.EncodeToString(sum[:]),
		FrameCount: ffc,
		Frames:     buf,
	})
	cueLibCache[path] = lib
	p.cueLibSave(subdir, lib)
}

func (p *Parser) cueLibSave(subdir string, lib *cueLibFile) {
	b, err := json.Marshal(lib)
	if err != nil {
		return
	}
	_ = p.Cache.Write(subdir, "adlib.json", string(b))
}

// cueLibMatchFrames 逐帧判断是否与素材库里的任一参考帧一致（纹理帧 + 签名预筛 + MAD ≤ cueSSMaxDiff）。
func cueLibMatchFrames(lib *cueLibFile, frames [][]byte) []bool {
	n := cueTrimW * cueTrimH
	flags := make([]bool, len(frames))
	if lib == nil || len(frames) == 0 {
		return flags
	}
	type libRef struct {
		sig [cueSigCols * cueSigRows]byte
		f   []byte
	}
	refs := make([]libRef, 0, 512)
	for _, c := range lib.Creatives {
		fc := len(c.Frames) / n
		for i := 0; i < fc; i++ {
			f := c.Frames[i*n : (i+1)*n]
			refs = append(refs, libRef{sig: cueSig(f), f: f})
		}
	}
	if len(refs) == 0 {
		return flags
	}
	for i, fr := range frames {
		if len(fr) != n || !cueTextured(fr) {
			continue
		}
		sig := cueSig(fr)
		for k := range refs {
			if cueSigDist(&sig, &refs[k].sig) > cueSSSigMaxDiff {
				continue
			}
			if grayMeanAbsDiff(fr, refs[k].f) <= cueSSMaxDiff {
				flags[i] = true
				break
			}
		}
	}
	return flags
}

// firstLongCueRun 返回 flags 中第一个长度 ≥ need 的连续 true 区间起点（无则 -1）。
func firstLongCueRun(flags []bool, need int) int {
	i := 0
	for i < len(flags) {
		if !flags[i] {
			i++
			continue
		}
		s := i
		for i < len(flags) && flags[i] {
			i++
		}
		if i-s >= need {
			return s
		}
	}
	return -1
}

// lastLongCueRun 返回 flags 中最后一个长度 ≥ need 的连续 true 区间右端（半开，无则 -1）。
func lastLongCueRun(flags []bool, need int) int {
	res := -1
	i := 0
	for i < len(flags) {
		if !flags[i] {
			i++
			continue
		}
		s := i
		for i < len(flags) && flags[i] {
			i++
		}
		if i-s >= need {
			res = i
		}
	}
	return res
}

// refineCuePodByLibrary 用站点广告素材库给「只有一个插播位」的片定界。
// pod 为 1-based 闭区间 [a,b]；返回 nil 表示素材库没有可用匹配（保守：整段原样保留，不删任何段）。
//
//	首段：与素材库一致的第一段连续帧（≥ cueSSRunFrames 帧）即广告起点；广告一直延续到该段末尾。
//	末段：与素材库一致的最后一长段连续帧即广告终点；广告从该段开头延续而来。
//	中间段：位于首段广告起点与末段广告终点之间 → 整段广告。
//	之后同样走「局部细化 → 硬切点吸附 → 逐段决策」，与其他路径完全一致。
func (p *Parser) refineCuePodByLibrary(segs []Segment, pod [2]int, base, subdir string) *cueSelfSupResult {
	lib := p.cueLibLoad(subdir)
	if lib == nil {
		return nil
	}
	f, l := pod[0], pod[1]
	if f < 1 || l > len(segs) || f > l {
		return nil
	}
	multi := f != l
	idxs := []int{f}
	if multi {
		idxs = []int{f, l}
	}
	grams := p.cueSelfSupGrams(segs, idxs, base)
	gf := grams[f]
	if gf == nil {
		return nil
	}
	var gl *cueGram
	if multi {
		gl = grams[l]
		if gl == nil {
			return nil
		}
	}
	res := &cueSelfSupResult{Version: CueSelfSupVersion, Trims: map[int]SegmentTrim{}, AdFrac: map[int]float64{}}
	for i := f; i <= l; i++ {
		res.Compared = append(res.Compared, i)
	}
	adFrames := map[int][]bool{}
	const reason = "广告判定依据：站点广告素材库（同一套广告素材跨片复用）"
	if multi {
		ff := cueLibMatchFrames(lib, gf.Frames)
		s0 := firstLongCueRun(ff, cueSSRunFrames)
		if s0 < 0 {
			return nil
		}
		lf := cueLibMatchFrames(lib, gl.Frames)
		e0 := lastLongCueRun(lf, cueSSRunFrames)
		if e0 <= 0 {
			return nil
		}
		adFrames[f] = make([]bool, len(gf.Frames))
		markFrames(adFrames[f], s0, len(gf.Frames))
		adFrames[l] = make([]bool, len(gl.Frames))
		markFrames(adFrames[l], 0, e0)
		for i := f + 1; i < l; i++ {
			res.Drops = append(res.Drops, i)
			res.AdFrac[i] = 1
		}
		grouped := [][]*cueGram{{gf, gl}}
		p.decideCueFrames(res, grouped, adFrames, segs, base, reason)
	} else {
		adFrames[f] = cueLibMatchFrames(lib, gf.Frames)
		grouped := [][]*cueGram{{gf}}
		p.decideCueFrames(res, grouped, adFrames, segs, base, reason)
	}
	res.Drops = uniqueInts(res.Drops)
	sort.Ints(res.Drops)
	sort.Slice(res.Hits, func(i, j int) bool {
		if res.Hits[i].Index != res.Hits[j].Index {
			return res.Hits[i].Index < res.Hits[j].Index
		}
		return res.Hits[i].Start < res.Hits[j].Start
	})
	return res
}

package core

// cue_plan.go：插播位定界结果的缓存与编排。
//
// 定界算法见 cue_selfsup.go（跨插播位重复素材自监督）。这里只负责：
//   - 缓存键（算法版本 + 链接 + 播放列表正文 + cue 配置）；
//   - 结果落盘/读取（cache/<站点>/<key>.cuetrim.json）；
//   - 把结果拆成「段内裁剪 trims」与「整段删除 drops」。

import (
	"encoding/json"
	"os"
	"strconv"
	"strings"
)

// CueTrimPlan 一次插播位定界的产物（同时用于磁盘缓存）。
type CueTrimPlan struct {
	Version   string              `json:"version"`
	Trims     map[int]SegmentTrim `json:"trims"`
	Drops     []int               `json:"drops"`
	Hits      []SegmentRange      `json:"hits,omitempty"`
	Warnings  []string            `json:"warnings,omitempty"`
	AdFrac    map[int]float64     `json:"ad_frac,omitempty"`
	Compared  []int               `json:"compared,omitempty"`
	Completed bool                `json:"completed"`
}

// CueTrimRecord 一次解析的全部定界结果。
type CueTrimRecord struct {
	Version string         `json:"version"`
	Link    string         `json:"link"`
	Plans   []*CueTrimPlan `json:"plans"`
}

// cueTrimKey 参与缓存键的配置摘要。
func cueTrimKey(link, content string, site *Site) string {
	var sb strings.Builder
	sb.WriteString(CueSelfSupVersion)
	sb.WriteString("|")
	sb.WriteString(link)
	sb.WriteString("|")
	sb.WriteString(content)
	sb.WriteString("|")
	for _, c := range site.CueSeconds {
		sb.WriteString(strconv.FormatFloat(c, 'f', 2, 64))
		sb.WriteString(",")
	}
	sb.WriteString("|")
	sb.WriteString(strconv.FormatFloat(site.CueMaxBlockSec, 'f', 2, 64))
	sb.WriteString("|")
	sb.WriteString(strconv.Itoa(site.CueMaxBlockSegs))
	return CacheKey(sb.String())
}

func (p *Parser) loadCueTrimRecord(subdir, key string) *CueTrimRecord {
	if p.Cache == nil {
		return nil
	}
	b, err := os.ReadFile(p.Cache.Path(subdir, strings.TrimSuffix(key, ".m3u8")+".cuetrim.json"))
	if err != nil {
		return nil
	}
	var rec CueTrimRecord
	if json.Unmarshal(b, &rec) != nil || rec.Version != CueSelfSupVersion {
		return nil
	}
	for _, plan := range rec.Plans {
		if plan == nil || plan.Version != CueSelfSupVersion || !plan.Completed {
			return nil
		}
	}
	return &rec
}

func (p *Parser) saveCueTrimRecord(subdir, key string, rec *CueTrimRecord) {
	if p.Cache == nil || rec == nil {
		return
	}
	b, err := json.Marshal(rec)
	if err != nil {
		return
	}
	_ = p.Cache.Write(subdir, strings.TrimSuffix(key, ".m3u8")+".cuetrim.json", string(b))
}

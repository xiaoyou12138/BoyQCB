package core

import "time"

// 段内净化版本号参与缓存键。算法、模板或转码命令发生不兼容变化时必须递增。
const (
	RangeCleanVersion  = "range-clean-v1"
	TrimEncoderVersion = "libx264-veryfast-crf18-aac160-mux0-v1"
)

const (
	templateThumbW     = 32
	templateThumbH     = 18
	templateSampleStep = 5 // 学习时每 5 帧取一个 32x18 灰度缩略图
	templateMaxDiff    = 8.0
	rangeMaxBlockSec   = 120.0 // 只为不超过该时长的 DISCONTINUITY 块跑模板提取
)

// SegmentRange 一条段内广告区间。[Start,End] 为相对该段第一帧视频的秒数。
type SegmentRange struct {
	Index int     `json:"index"`
	Start float64 `json:"start"`
	End   float64 `json:"end"`
	Kind  string  `json:"kind,omitempty"`
}

// TimeRange 段内时间区间（测试页展示用）
type TimeRange struct {
	Start float64 `json:"start"`
	End   float64 `json:"end"`
}

// SegmentTrim 一段 TS 要保留的视频帧区间 [StartFrame,EndFrame)。
// 当前只支持保留前缀或后缀；自动检测到中间区间时会保守地整段丢弃。
type SegmentTrim struct {
	Index      int     `json:"index"`
	SourceURL  string  `json:"source_url"`
	StartFrame int     `json:"start_frame"`
	EndFrame   int     `json:"end_frame"`
	TotalFrame int     `json:"total_frame"`
	FPS        float64 `json:"fps"`
	// Duration 是重编码后用于 m3u8 #EXTINF 的预计时长，含音频起始偏移。
	Duration float64 `json:"duration"`
}

// CleanPlan 一份净化 m3u8 对应的段内裁剪计划，供缓存后的媒体端点恢复。
type CleanPlan struct {
	Version     string              `json:"version"`
	SiteID      string              `json:"site_id,omitempty"`
	Link        string              `json:"link,omitempty"`
	SubURL      string              `json:"sub_url,omitempty"`
	CacheSubdir string              `json:"cache_subdir,omitempty"`
	Trims       map[int]SegmentTrim `json:"trims,omitempty"`
	Drops       []int               `json:"drops,omitempty"`
	RangeHits   []SegmentRange      `json:"range_hits,omitempty"`
	TemplateIDs []string            `json:"template_ids,omitempty"`
}

// TemplateSample 模板中的一个时间点及其低分辨率灰度缩略图。
// Time 是从广告片段起点开始计算的秒数；Thumb 长度为 width*height。
type TemplateSample struct {
	Time  float64 `json:"time"`
	Thumb []byte  `json:"thumb"`
}

// AdTemplate 从人工标记的段内广告区间学习出的可复用视觉模板。
// 只保存去标识化的低分辨率帧特征，不保存原始视频、URL 或用户画面。
type AdTemplate struct {
	ID          string           `json:"id"`
	Version     int              `json:"version"`
	Width       int              `json:"width"`
	Height      int              `json:"height"`
	FrameCount  int              `json:"frame_count"`
	FPS         float64          `json:"fps"`
	Duration    float64          `json:"duration"`
	SampleEvery float64          `json:"sample_every"`
	Samples     []TemplateSample `json:"samples"`
	FrameDiff   float64          `json:"max_mean_diff"` // 学习时自测得分（0 表示源素材完全一致）
	CreatedAt   string           `json:"created_at"`
}

// LearnRange 段内标记传给学习器的中间结构（core 不反向依赖 store）。
type LearnRange struct {
	Index int     `json:"index"`
	Dur   float64 `json:"dur"`
	Start float64 `json:"start"`
	End   float64 `json:"end"`
	URL   string  `json:"url"`
	Kind  string  `json:"kind"`
	WasAd bool    `json:"was_ad"`
}

// RangeDetectResult 模板检测得到的段内裁剪结果。
type RangeDetectResult struct {
	Trims         map[int]SegmentTrim
	Drops         []int
	RangeHits     []SegmentRange
	TemplateIDs   []string
	BlockSegments []int // 被模板命中的整块段号（全量），用于替换旧的整段粗命中
	FallbackDrops []int // 检测所需的抓取/解码失败时，保守整段丢弃
	Errors        []string
}

func defaultTemplateTimeout() time.Duration { return 45 * time.Second }

package web

import (
	"encoding/json"
	"reflect"
	"testing"

	"dytt_parser_go/internal/core"
)

// 站点编辑表单保存（PUT，整体替换）不带这些字段时，必须继承旧值：
// 否则「编辑站点 → 保存」会把 cue 规则、段内模板、保护指纹等一并清空。
func TestInheritUnmanagedSiteFieldsWhenOmitted(t *testing.T) {
	old := &core.Site{
		ID: "xg", Name: "西瓜", DetectMode: "cueblock", CueTrimMode: "selfsup",
		CueSeconds: []float64{600, 1820, 3640, 6060}, CueWindow: 8, CueMaxBlockSec: 35, CueMaxBlockSegs: 5,
		KeepFingerprint: []float64{1, 2}, KeepFingerprints: [][]float64{{3, 4}}, AdsHashes: []core.HashGroup{{}},
		AdTemplates: []core.AdTemplate{{}}, RangeGateK: 0.6, RangeBlockPolicy: "drop",
	}
	// 旧版前端（不带 cue_*）保存时发出的表单
	payload := []byte(`{"id":"xg","name":"西瓜","detect_mode":"cueblock","cue_trim_mode":"selfsup","sort":2,"enabled":true}`)
	var f core.Site
	if err := json.Unmarshal(payload, &f); err != nil {
		t.Fatal(err)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(payload, &raw); err != nil {
		t.Fatal(err)
	}
	inheritUnmanagedSiteFields(&f, old, raw)

	if !reflect.DeepEqual(f.CueSeconds, old.CueSeconds) {
		t.Fatalf("cue_seconds 被清掉/改写: %v", f.CueSeconds)
	}
	if f.CueWindow != 8 || f.CueMaxBlockSec != 35 || f.CueMaxBlockSegs != 5 {
		t.Fatalf("cue 参数被清掉: window=%v maxSec=%v maxSegs=%v", f.CueWindow, f.CueMaxBlockSec, f.CueMaxBlockSegs)
	}
	if !reflect.DeepEqual(f.KeepFingerprint, old.KeepFingerprint) ||
		!reflect.DeepEqual(f.KeepFingerprints, old.KeepFingerprints) ||
		!reflect.DeepEqual(f.AdsHashes, old.AdsHashes) ||
		!reflect.DeepEqual(f.AdTemplates, old.AdTemplates) {
		t.Fatalf("学习成果字段被清掉: %+v", f)
	}
	if f.RangeGateK != 0.6 || f.RangeBlockPolicy != "drop" {
		t.Fatalf("闸门/策略被清掉: %v %q", f.RangeGateK, f.RangeBlockPolicy)
	}
	// 表单管理的字段按请求值走
	if f.Name != "西瓜" || f.CueTrimMode != "selfsup" || f.Sort != 2 || !f.Enabled {
		t.Fatalf("表单字段异常: %+v", f)
	}
}

// 请求里显式给出字段（含空数组/0）时优先用请求值：新前端改 cue、API 主动清空都要生效。
func TestInheritUnmanagedSiteFieldsExplicitWins(t *testing.T) {
	old := &core.Site{
		CueSeconds: []float64{600, 1820, 3640, 6060}, CueWindow: 8, CueMaxBlockSec: 35, CueMaxBlockSegs: 5,
		KeepFingerprint: []float64{1, 2}, AdTemplates: []core.AdTemplate{{}}, RangeGateK: 0.6, RangeBlockPolicy: "drop",
	}
	payload := []byte(`{"name":"西瓜","detect_mode":"cueblock","cue_trim_mode":"selfsup",` +
		`"cue_seconds":[600,920,1820],"cue_window":10.5,"cue_max_block_sec":30,"cue_max_block_segs":4,` +
		`"ad_templates":[],"keep_fingerprint":[],"range_gate_k":0,"range_block_policy":""}`)
	var f core.Site
	if err := json.Unmarshal(payload, &f); err != nil {
		t.Fatal(err)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(payload, &raw); err != nil {
		t.Fatal(err)
	}
	inheritUnmanagedSiteFields(&f, old, raw)

	if !reflect.DeepEqual(f.CueSeconds, []float64{600, 920, 1820}) {
		t.Fatalf("显式 cue_seconds 被覆盖: %v", f.CueSeconds)
	}
	if f.CueWindow != 10.5 || f.CueMaxBlockSec != 30 || f.CueMaxBlockSegs != 4 {
		t.Fatalf("显式 cue 参数被覆盖: %+v", f)
	}
	if len(f.AdTemplates) != 0 || len(f.KeepFingerprint) != 0 || f.RangeGateK != 0 || f.RangeBlockPolicy != "" {
		t.Fatalf("显式清空的字段又被继承回来: %+v", f)
	}
}

// 显式传空 cue_seconds 应清空（把 cueblock 切成无插播位规则），证明继承不是强制的。
func TestInheritUnmanagedSiteFieldsExplicitClearCues(t *testing.T) {
	old := &core.Site{CueSeconds: []float64{600, 1820}, CueWindow: 8, CueMaxBlockSec: 35, CueMaxBlockSegs: 5}
	payload := []byte(`{"detect_mode":"cueblock","cue_seconds":[],"cue_window":0,"cue_max_block_sec":0,"cue_max_block_segs":0}`)
	var f core.Site
	if err := json.Unmarshal(payload, &f); err != nil {
		t.Fatal(err)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(payload, &raw); err != nil {
		t.Fatal(err)
	}
	inheritUnmanagedSiteFields(&f, old, raw)
	if len(f.CueSeconds) != 0 || f.CueWindow != 0 || f.CueMaxBlockSec != 0 || f.CueMaxBlockSegs != 0 {
		t.Fatalf("显式清空未生效: %+v", f)
	}
}

package web

import (
	"net/http"
	"os"
	"strconv"
	"strings"

	"dytt_parser_go/internal/core"
)

// handleCleanTS 是对外净化 M3U8 中“段内裁剪片段”的媒体端点。
// 只接受由本服务写出的 plan sidecar 中登记的裁剪区间，不接收任意 URL/时间，避免成为任意转码或 SSRF 入口。
func (s *Server) handleCleanTS(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	sub := r.URL.Query().Get("sub")
	key := r.URL.Query().Get("k")
	if !safePlanPart(sub, true) || !safePlanPart(strings.TrimSuffix(key, ".m3u8"), false) {
		http.Error(w, "bad plan reference", http.StatusBadRequest)
		return
	}
	plan := core.ReadCleanPlan(s.cacheDir, sub, key)
	if plan == nil || plan.Version != core.RangeCleanVersion {
		http.Error(w, "plan not found", http.StatusNotFound)
		return
	}
	idx, err := strconv.Atoi(r.URL.Query().Get("i"))
	if err != nil {
		http.Error(w, "bad segment index", http.StatusBadRequest)
		return
	}
	trim, ok := plan.Trims[idx]
	if !ok || trim.Index != idx {
		http.Error(w, "segment has no trim", http.StatusNotFound)
		return
	}
	p := s.parser_()
	path, err := p.MaterializeSegmentTrim(trim, plan.CacheSubdir)
	if err != nil {
		http.Error(w, "trim failed: "+err.Error(), http.StatusBadGateway)
		return
	}
	f, err := os.Open(path)
	if err != nil {
		http.Error(w, "trim cache unreadable", http.StatusInternalServerError)
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		http.Error(w, "trim cache stat failed", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "video/mp2t")
	http.ServeContent(w, r, "segment.ts", st.ModTime(), f)
}

// safePlanPart 只允许站点缓存子目录（不含路径分隔）和纯字母数字/连字符/下划线的缓存键。
func safePlanPart(v string, allowEmpty bool) bool {
	if v == "" {
		return allowEmpty
	}
	if v == "." || v == ".." || strings.ContainsAny(v, `/\`) || strings.Contains(v, "..") {
		return false
	}
	if allowEmpty {
		for _, r := range v {
			if !(r == '-' || r == '_' || r == '.' || (r >= '0' && r <= '9') ||
				(r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || r > 0x7f) {
				return false
			}
		}
		return true
	}
	for _, r := range v {
		if !(r == '-' || r == '_' || (r >= '0' && r <= '9') || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z')) {
			return false
		}
	}
	return true
}

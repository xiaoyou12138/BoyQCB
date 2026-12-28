package web

import (
	"net/http"
	"strings"

	"dytt_parser_go/internal/core"
)

// handleInstallFFmpeg 后台管理员显式触发：自动安装/修复系统 ffmpeg（仅 Linux）。
// 不接受任何用户输入命令；安装完成后清空工具缓存，让下一次调用自动落到系统工具。
func (s *Server) handleInstallFFmpeg(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusOK, map[string]interface{}{"code": 405, "msg": "方法不允许"})
		return
	}
	out, err := core.InstallSystemFFmpeg()
	tail := strings.TrimSpace(out)
	if len(tail) > 1500 {
		tail = tail[len(tail)-1500:]
	}
	if err != nil {
		s.logger.Write("WARN", "admin", "一键安装 ffmpeg 失败: "+err.Error())
		writeJSON(w, http.StatusOK, map[string]interface{}{"code": 500, "msg": err.Error(), "output": tail})
		return
	}
	s.logger.Write("INFO", "admin", "一键安装 ffmpeg 成功并已通过验活")
	writeJSON(w, http.StatusOK, map[string]interface{}{"code": 200, "msg": "ffmpeg 安装成功并已验活，请重新点「列出切点」", "output": tail})
}

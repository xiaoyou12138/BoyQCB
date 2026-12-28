package core

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

var (
	ffmpegVersionCache sync.Map // absolute path -> bool (supports -fps_mode)
	mediaResolvedCache sync.Map // tool -> string (working absolute path)
	ffmpegVersionRe    = regexp.MustCompile(`(?m)^ffmpeg version n?(\d+)\.`)
)

// mediaExecPath 定位 ffmpeg/ffprobe。服务器（systemd/supervisor/计划任务）的 PATH
// 往往比登录 shell 短，ffmpeg 已装在 /usr/bin 或程序目录下仍会报 not found。
// 顺序：显式环境变量 → 程序目录/常用子目录 → PATH → 各平台常见安装绝对路径。
func mediaExecPath(tool string) (string, error) {
	tool = strings.ToLower(strings.TrimSpace(tool))
	if tool != "ffmpeg" && tool != "ffprobe" {
		return "", fmt.Errorf("不支持的媒体工具: %s", tool)
	}
	if v, ok := mediaResolvedCache.Load(tool); ok {
		if p, _ := v.(string); p != "" && existingToolFile(p) != "" {
			return p, nil
		}
		mediaResolvedCache.Delete(tool)
	}

	envName := "QCB_" + strings.ToUpper(tool)
	altEnv := strings.ToUpper(tool) + "_PATH"
	for _, k := range []string{envName, altEnv} {
		v := strings.TrimSpace(os.Getenv(k))
		if v == "" {
			continue
		}
		if p := existingToolFile(v); p != "" {
			abs, _ := filepath.Abs(p)
			if abs == "" {
				abs = p
			}
			if err := probeMediaBinary(abs, tool); err != nil {
				return "", fmt.Errorf("%s=%q 不可用: %w", k, v, err)
			}
			mediaResolvedCache.Store(tool, abs)
			return abs, nil
		}
		return "", fmt.Errorf("%s=%q 指向的文件不存在或不可执行", k, v)
	}

	exeName := tool
	if runtime.GOOS == "windows" {
		exeName += ".exe"
	}
	dirs := make([]string, 0, 8)
	if exe, err := os.Executable(); err == nil {
		dirs = append(dirs, filepath.Dir(exe))
	}
	if wd, err := os.Getwd(); err == nil {
		dirs = append(dirs, wd)
	}
	candidates := []string{}
	for _, d := range dirs {
		candidates = append(candidates,
			filepath.Join(d, exeName),
			filepath.Join(d, "bin", exeName),
			filepath.Join(d, "tools", exeName),
			filepath.Join(d, "tools", "ffmpeg", "bin", exeName),
			filepath.Join(d, "tools", "ffmpeg", exeName),
			filepath.Join(d, "ffmpeg", "bin", exeName),
			filepath.Join(d, "ffmpeg", exeName),
		)
	}
	if p, err := exec.LookPath(tool); err == nil {
		candidates = append([]string{p}, candidates...)
	}
	if runtime.GOOS == "windows" {
		for _, d := range []string{`C:\ffmpeg\bin`, `C:\Program Files\ffmpeg\bin`, `C:\Program Files (x86)\ffmpeg\bin`} {
			candidates = append(candidates, filepath.Join(d, exeName))
		}
	} else {
		linuxDirs := []string{"/usr/bin", "/usr/local/bin", "/bin", "/snap/bin", "/opt/ffmpeg/bin",
			"/usr/lib/jellyfin-ffmpeg", "/usr/lib/ffmpeg", "/usr/lib/x86_64-linux-gnu/ffmpeg"}
		for _, d := range linuxDirs {
			candidates = append(candidates, filepath.Join(d, tool))
		}
	}
	seen := map[string]bool{}
	tried := []string{}
	for _, c := range candidates {
		p := existingToolFile(c)
		if p == "" {
			continue
		}
		abs, err := filepath.Abs(p)
		if err != nil {
			abs = p
		}
		if seen[abs] {
			continue
		}
		seen[abs] = true
		if err := probeMediaBinary(abs, tool); err != nil {
			tried = append(tried, fmt.Sprintf("%s (%v)", abs, err))
			continue
		}
		mediaResolvedCache.Store(tool, abs)
		return abs, nil
	}
	if len(tried) > 0 {
		return "", fmt.Errorf("找到 %d 个 %s 候选，但运行 -version 均失败（自动跳过）：\n%s\n"+
			"请安装 Debian 官方 ffmpeg（apt-get install -y ffmpeg）或运行包内 install-ffmpeg.sh；"+
			"也可用 QCB_%s=/绝对路径/%s 指定可用程序后重启服务",
			len(tried), tool, strings.Join(tried, "\n"), strings.ToUpper(tool), exeName)
	}
	return "", fmt.Errorf("未找到 %s（已搜索 QCB_%s / %s_PATH、程序目录、PATH 和常见安装路径）。"+
		"请安装 ffmpeg（含 ffprobe）或运行包内 install-ffmpeg.sh；也可把 %s 放到程序目录或 "+
		"设置环境变量 QCB_%s=/绝对路径/%s 后重启服务",
		tool, strings.ToUpper(tool), strings.ToUpper(tool), exeName, strings.ToUpper(tool), exeName)
}

// probeMediaBinary 真正执行一次 -version，自动跳过已存在但会 SIGSEGV/无法运行的二进制。
func probeMediaBinary(path, tool string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, "-hide_banner", "-version")
	out, err := cmd.CombinedOutput()
	if err != nil {
		tail := strings.TrimSpace(string(out))
		if len(tail) > 200 {
			tail = tail[len(tail)-200:]
		}
		if tail == "" {
			tail = "无输出"
		}
		return fmt.Errorf("%v: %s", err, tail)
	}
	if !strings.Contains(strings.ToLower(string(out)), tool+" version") {
		return fmt.Errorf("未输出版本横幅")
	}
	return nil
}

func existingToolFile(path string) string {
	path = strings.TrimSpace(path)
	if path == "" {
		return ""
	}
	st, err := os.Stat(path)
	if err != nil || st.IsDir() {
		return ""
	}
	if runtime.GOOS != "windows" && st.Mode()&0111 == 0 {
		return ""
	}
	return path
}

func mediaCommand(ctx context.Context, tool string, args ...string) (*exec.Cmd, error) {
	path, err := mediaExecPath(tool)
	if err != nil {
		return nil, err
	}
	return exec.CommandContext(ctx, path, args...), nil
}

// CheckMediaTools 在下载整段 TS 之前快速确认 ffmpeg/ffprobe 可用，避免白抓大文件后才报错。
func CheckMediaTools() error {
	if _, err := mediaExecPath("ffmpeg"); err != nil {
		return err
	}
	_, err := mediaExecPath("ffprobe")
	return err
}

// videoFPSArgs 返回与当前 ffmpeg 版本匹配的“一帧进一帧出”参数。
// ffmpeg >= 5 使用 -fps_mode passthrough；旧版（如 2018 构建）用 -vsync 0。
// ffmpeg 7 对数字 -vsync 只给弃用警告，但在某些静态构建上会直接崩溃，不能继续写死旧参数。
func videoFPSArgs(ffmpegPath string) []string {
	if ffmpegSupportsFPSMode(ffmpegPath) {
		return videoFPSArgsForMajor(5)
	}
	return videoFPSArgsForMajor(0)
}

func videoFPSArgsForMajor(major int) []string {
	if major >= 5 {
		return []string{"-fps_mode", "passthrough"}
	}
	return []string{"-vsync", "0"}
}

func ffmpegSupportsFPSMode(ffmpegPath string) bool {
	if v, ok := ffmpegVersionCache.Load(ffmpegPath); ok {
		ok, _ := v.(bool)
		return ok
	}
	out, err := exec.Command(ffmpegPath, "-hide_banner", "-version").Output()
	major := 0
	if err == nil {
		major = ffmpegMajorFromVersion(out)
	}
	ok := major >= 5
	ffmpegVersionCache.Store(ffmpegPath, ok)
	return ok
}

func ffmpegMajorFromVersion(out []byte) int {
	m := ffmpegVersionRe.FindSubmatch(out)
	if m == nil {
		return 0
	}
	n, _ := strconv.Atoi(string(m[1]))
	return n
}

// InstallSystemFFmpeg 在 Linux 上通过系统包管理器安装官方 ffmpeg（Debian/Ubuntu 优先）。
// 仅由后台管理员显式触发，不接受外部命令参数；返回安装过程输出与最终验活结果。
func InstallSystemFFmpeg() (string, error) {
	if runtime.GOOS != "linux" {
		return "", fmt.Errorf("仅 Linux 支持一键安装；Windows 请使用包内 tools\\ffmpeg.exe")
	}
	script := "export DEBIAN_FRONTEND=noninteractive; " +
		"if command -v apt-get >/dev/null 2>&1; then apt-get update -y && apt-get install -y ffmpeg; " +
		"elif command -v yum >/dev/null 2>&1; then yum install -y ffmpeg; " +
		"elif command -v apk >/dev/null 2>&1; then apk add --no-cache ffmpeg; " +
		"else echo '未找到 apt-get/yum/apk'; exit 1; fi"
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "sh", "-c", script)
	out, err := cmd.CombinedOutput()
	mediaResolvedCache.Range(func(k, _ any) bool {
		mediaResolvedCache.Delete(k)
		return true
	})
	if err != nil {
		return string(out), fmt.Errorf("安装命令失败: %v", err)
	}
	if e := CheckMediaTools(); e != nil {
		return string(out), fmt.Errorf("安装完成但媒体工具仍不可用: %w", e)
	}
	return string(out), nil
}

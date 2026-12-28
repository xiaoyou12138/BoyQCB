package core

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

// cueFixtureDir 返回真实 TS 固件目录（benchdata/cuetrim/<case>）。
func cueFixtureDir(t *testing.T, c string) string {
	t.Helper()
	root := filepath.Join("..", "..", "benchdata", "cuetrim", c)
	if _, err := os.Stat(root); err != nil {
		t.Skipf("缺少真实样本固件 %s（跳过）", root)
	}
	return root
}

// cueFixtureServer 用固件目录起一个本地源站。
func cueFixtureServer(t *testing.T, dir string) (*httptest.Server, string) {
	t.Helper()
	fs := http.FileServer(http.Dir(dir))
	srv := httptest.NewServer(fs)
	t.Cleanup(srv.Close)
	return srv, srv.URL
}

// newCueTestParser 造一个可解码的 Parser（ffmpeg 不可用时跳过）。
func newCueTestParser(t *testing.T) *Parser {
	t.Helper()
	dir := t.TempDir()
	p := NewParser(&Settings{FetchTimeout: 60, MatchTolerance: 0.05}, nil, nil, dir)
	p.UA = "Mozilla/5.0 (test)"
	if _, err := mediaCommand(t.Context(), "ffmpeg", "-hide_banner", "-version"); err != nil {
		t.Skip("ffmpeg 不可用（跳过真实解码测试）")
	}
	return p
}

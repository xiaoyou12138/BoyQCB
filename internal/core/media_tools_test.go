package core

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func fakeScript(t *testing.T, dir, name, body string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		name += ".bat"
		body = "@echo off\r\n" + strings.ReplaceAll(body, "\n", "\r\n")
	} else {
		body = "#!/bin/sh\n" + body
	}
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(body), 0755); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestMediaExecPathEnvOverride(t *testing.T) {
	dir := t.TempDir()
	fake := fakeScript(t, dir, "ffmpeg", "echo ffmpeg version 4.1.0 Copyright (c) 2000-2021\n")
	t.Setenv("QCB_FFMPEG", fake)
	mediaResolvedCache.Delete("ffmpeg")
	got, err := mediaExecPath("ffmpeg")
	if err != nil {
		t.Fatalf("mediaExecPath: %v", err)
	}
	if got != fake {
		t.Fatalf("got %q, want %q", got, fake)
	}
}

func TestMediaExecPathSkipsCrashingBinary(t *testing.T) {
	dir := t.TempDir()
	bad := fakeScript(t, dir, "ffmpeg", "exit /b 139\n")
	good := fakeScript(t, dir, "ffprobe", "echo ffprobe version 5.2.0\n")
	t.Setenv("QCB_FFMPEG", bad)
	t.Setenv("QCB_FFPROBE", good)
	mediaResolvedCache.Delete("ffmpeg")
	mediaResolvedCache.Delete("ffprobe")
	if _, err := mediaExecPath("ffmpeg"); err == nil || !strings.Contains(err.Error(), "不可用") {
		t.Fatalf("crashing explicit tool must be rejected: %v", err)
	}
	if got, err := mediaExecPath("ffprobe"); err != nil || got != good {
		t.Fatalf("working explicit tool must be selected: %q %v", got, err)
	}
}

func TestMediaExecPathMissingHasActionableMessage(t *testing.T) {
	t.Setenv("QCB_FFPROBE", filepath.Join(t.TempDir(), "not-there"))
	_, err := mediaExecPath("ffprobe")
	if err == nil {
		t.Fatal("expected error")
	}
	if !strings.Contains(err.Error(), "QCB_FFPROBE") {
		t.Fatalf("error should mention QCB_FFPROBE: %v", err)
	}
}

func TestFFmpegMajorFromVersion(t *testing.T) {
	cases := []struct {
		out  string
		want int
	}{
		{"ffmpeg version 7.0.2-static https://johnvansickle.com/ffmpeg/\n", 7},
		{"ffmpeg version 5.1.2 Copyright (c) 2000-2022\n", 5},
		{"ffmpeg version 4.4.2-0ubuntu0.22.04.1\n", 4},
		{"ffmpeg version N-92722-gf22fcd4483 Copyright (c) 2000-2018\n", 0},
	}
	for _, c := range cases {
		if got := ffmpegMajorFromVersion([]byte(c.out)); got != c.want {
			t.Errorf("major(%q) = %d, want %d", c.out, got, c.want)
		}
	}
}

func TestVideoFPSArgsByMajor(t *testing.T) {
	for major, want := range map[int]string{4: "-vsync", 0: "-vsync", 5: "-fps_mode", 7: "-fps_mode"} {
		got := videoFPSArgsForMajor(major)
		if len(got) == 0 || got[0] != want {
			t.Errorf("major %d: got %v, want first %s", major, got, want)
		}
	}
}

package core

import (
	"bytes"
	"testing"
)

// 源站部分 TS 片段前挂了 77 字节的 16×16 PNG 占位图（0450.ts 实测）：
// 解码前必须剥掉前缀，否则 ffmpeg 按 PNG 解出 0 帧、该段判不出来。
func TestNormalizeTSPrefix(t *testing.T) {
	mkTS := func(packets int) []byte {
		b := make([]byte, packets*188)
		for i := 0; i < packets; i++ {
			b[i*188] = 0x47
			for j := 1; j < 188; j++ {
				b[i*188+j] = byte(0x10 + (i+j)%0x30) // 非 0x47
			}
		}
		return b
	}
	// 构造 77 字节「PNG 前缀」（非 TS）+ 8 个 TS 包
	prefix := bytes.Repeat([]byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a}, 10)[:77]
	ts := mkTS(8)
	raw := append(append([]byte{}, prefix...), ts...)

	got := normalizeTSPrefix(raw)
	if !bytes.Equal(got, ts) {
		t.Fatalf("应剥掉 %d 字节前缀，实际结果长度 %d（原 %d，期望 %d）", len(prefix), len(got), len(raw), len(ts))
	}

	// 本来就是 TS：原样返回
	plain := mkTS(4)
	got2 := normalizeTSPrefix(plain)
	if !bytes.Equal(got2, plain) {
		t.Fatalf("正常 TS 不应被改动")
	}

	// 非 TS 数据（找不到同步字节）：原样返回
	junk := bytes.Repeat([]byte{0x01, 0x02, 0x03}, 500)
	got3 := normalizeTSPrefix(junk)
	if !bytes.Equal(got3, junk) {
		t.Fatalf("非 TS 数据应原样返回")
	}
}

package web

import (
	"testing"

	"dytt_parser_go/internal/store"
)

func TestValidateMarkRanges(t *testing.T) {
	ok := []store.MarkRange{{Index: 1, Dur: 13.103, Start: 3.92, End: 13.08, URL: "http://x/1.ts", Kind: store.MarkAd}}
	if got := validateMarkRanges(ok, 10); got != "" {
		t.Fatalf("合法区间被拒绝: %s", got)
	}
	bad := []store.MarkRange{
		{Index: 1, Dur: 13, Start: 3, End: 5, URL: "http://x/1.ts", Kind: store.MarkAd},
		{Index: 1, Dur: 13, Start: 4, End: 6, URL: "http://x/1.ts", Kind: store.MarkKeep},
	}
	if got := validateMarkRanges(bad, 10); got == "" {
		t.Fatal("重叠区间应被拒绝")
	}
	bad[0].Index = 11
	if got := validateMarkRanges(bad[:1], 10); got == "" {
		t.Fatal("越界段号应被拒绝")
	}
	if got := validateMarkRanges([]store.MarkRange{{Index: 1, Start: -1, End: 1, URL: "u", Kind: "ad"}}, 10); got == "" {
		t.Fatal("负起点应被拒绝")
	}
}

func TestSafePlanPart(t *testing.T) {
	for _, v := range []string{"../x", "a/b", `a\b`, "a..b", "a b"} {
		if safePlanPart(v, true) {
			t.Fatalf("不安全缓存子目录被接受: %q", v)
		}
	}
	if !safePlanPart("xgplay-1", true) || !safePlanPart("0123abcdef", false) {
		t.Fatal("合法缓存参数被拒绝")
	}
	if safePlanPart("abc/../x", false) {
		t.Fatal("非法缓存键被接受")
	}
}

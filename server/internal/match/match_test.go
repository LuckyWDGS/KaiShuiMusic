package match

import (
	"math"
	"testing"
)

func TestCompareIdentityAndVersion(t *testing.T) {
	orig := Track{Title: "测试歌曲", Artist: "原唱歌手", Duration: 180}
	for _, tc := range []struct {
		title, artist string
		duration      int
		want          bool
	}{
		{orig.Title, orig.Artist, 183, true},
		{orig.Title + "（正式版）", orig.Artist, 180, true},
		{orig.Title + " [Official]", orig.Artist, 180, true},
		{orig.Title, orig.Artist, 0, true},
		{orig.Title, "翻唱歌手", 180, false},
		{orig.Title + " (Live)", orig.Artist, 180, false},
		{orig.Title + "（伴奏）", orig.Artist, 180, false},
		{orig.Title + " (DJ Remix)", orig.Artist, 180, false},
		{orig.Title + " (Sped Up)", orig.Artist, 180, false},
		{orig.Title + " 1.25x", orig.Artist, 180, false},
		{orig.Title + "（片段）", orig.Artist, 180, false},
		{orig.Title, orig.Artist, 210, false},
		{orig.Title, orig.Artist + " / 合作歌手", 180, true},
		{orig.Title, "合作歌手 feat. " + orig.Artist, 180, true},
		{"完全不同的歌", orig.Artist, 180, false},
	} {
		_, got := Compare(orig, Track{Title: tc.title, Artist: tc.artist, Duration: tc.duration})
		if got != tc.want {
			t.Errorf("%s / %s / %d: got=%v want=%v", tc.title, tc.artist, tc.duration, got, tc.want)
		}
	}
}

func TestCompareResult(t *testing.T) {
	result, ok := Compare(Track{Title: "Song", Artist: "A", Duration: 200}, Track{Title: "song", Artist: "a", Duration: 196})
	if !ok || result.Score != 1 || result.DurationDiff != 4 {
		t.Fatalf("result = %+v, %v", result, ok)
	}
	// 只有一边知道时长时不计差值。
	result, ok = Compare(Track{Title: "Song", Artist: "A"}, Track{Title: "Song", Artist: "A", Duration: 196})
	if !ok || result.DurationDiff != 0 {
		t.Fatalf("unknown duration: result = %+v, %v", result, ok)
	}
}

func TestVersionMarkersMustAgree(t *testing.T) {
	if !SameVersion("海阔天空 (Live)", "海阔天空（演唱会）") {
		t.Fatal("live markers in different languages should agree")
	}
	if SameVersion("海阔天空 (Live)", "海阔天空") {
		t.Fatal("live recording matched studio version")
	}
}

func TestVerifiedArtistAliasesAreExact(t *testing.T) {
	for _, tc := range []struct {
		left, right string
		want        bool
	}{
		{"Zealot周星星", "周星星", true},
		{"周星星", "Zealot周星星", true},
		{"Zealot周星星 / 合作歌手", "周星星", true},
		{"Another周星星", "周星星", false},
		{"Zealot周星星", "星星", false},
		{"周杰伦", "周杰倫", false},
	} {
		if got := ArtistsMatch(tc.left, tc.right); got != tc.want {
			t.Errorf("%s / %s: got=%v want=%v", tc.left, tc.right, got, tc.want)
		}
	}
}

func TestEmptyOriginalArtistMatchesAnything(t *testing.T) {
	if !ArtistsMatch("  ", "任何人") {
		t.Fatal("empty original artist should match")
	}
	if ArtistsMatch("某人", "") {
		t.Fatal("empty candidate artist should not match a known artist")
	}
}

func TestDurationTolerance(t *testing.T) {
	for expected, want := range map[int]int{0: 5, 60: 5, 125: 5, 150: 6, 200: 8, 300: 12, 600: 12} {
		if got := DurationTolerance(expected); got != want {
			t.Errorf("DurationTolerance(%d) = %d, want %d", expected, got, want)
		}
	}
}

func TestDurationMatches(t *testing.T) {
	for _, tc := range []struct {
		expected      int
		actual        float64
		authoritative bool
		want          bool
	}{
		{180, 180.4, false, true},
		{180, 187, false, true},
		{180, 188, false, false},
		{180, 60, false, false},
		{0, 60, false, false},
		{0, 60, true, true},
		{180, 0, true, false},
		{180, math.NaN(), true, false},
		{180, math.Inf(1), true, false},
	} {
		if got := DurationMatches(tc.expected, tc.actual, tc.authoritative); got != tc.want {
			t.Errorf("DurationMatches(%d, %v, %v) = %v, want %v", tc.expected, tc.actual, tc.authoritative, got, tc.want)
		}
	}
}

func TestNormalizeAndSimilarity(t *testing.T) {
	if got := Normalize("Hello, World! 你好·世界 123"); got != "helloworld你好世界123" {
		t.Fatalf("Normalize = %q", got)
	}
	for _, tc := range []struct {
		a, b string
		want float64
	}{
		{"abc", "abc", 1},
		{"", "abc", 0},
		{"abcd", "abce", 0.75},
		{"晴天", "晴天娃娃", 0.5},
		{"ab", "cd", 0},
	} {
		if got := Similarity(tc.a, tc.b); math.Abs(got-tc.want) > 1e-9 {
			t.Errorf("Similarity(%q, %q) = %v, want %v", tc.a, tc.b, got, tc.want)
		}
	}
}

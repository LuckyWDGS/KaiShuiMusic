// Package match decides whether a search result on one platform is the same
// recording as a track from another platform: same title (ignoring
// annotations), overlapping artists, the same version (live, remix, sped-up …)
// and a duration within tolerance.
//
// The package is pure and has no dependency on any platform SDK, so the rules
// can be tested and tuned in isolation.
package match

import (
	"math"
	"regexp"
	"strings"
	"unicode"
)

// MinTitleScore is the lowest normalised title similarity accepted as the same song.
const MinTitleScore = 0.9

// Track carries the fields a matcher needs.
type Track struct {
	Title    string
	Artist   string
	Duration int // seconds; 0 when unknown
}

// Result describes an accepted candidate.
type Result struct {
	Score        float64 // title similarity in [MinTitleScore, 1]
	DurationDiff int     // absolute difference in seconds; 0 when either side is unknown
}

var (
	titleAnnotation = regexp.MustCompile(`\([^)]*\)|（[^）]*）|\[[^\]]*\]|【[^】]*】`)
	artistSeparator = regexp.MustCompile(`(?i)\s+(?:feat\.?|ft\.?|featuring|and)\s+|[/、,，;&＆|+]`)
	// A title that carries one of these markers is a different recording from
	// one that does not, even when everything else matches.
	versionPatterns = []*regexp.Regexp{
		regexp.MustCompile(`(?i)\blive\b|现场|演唱会`),
		regexp.MustCompile(`(?i)\binstrumental\b|\bkaraoke\b|伴奏|纯音乐`),
		regexp.MustCompile(`(?i)\bcover\b|翻唱`),
		regexp.MustCompile(`(?i)\bremix\b|\bdj\b|混音`),
		regexp.MustCompile(`(?i)\bacoustic\b|不插电`),
		regexp.MustCompile(`(?i)\bsped[ -]?up\b|\bslowed\b|\b\d(?:\.\d+)?x\b|加速|慢速|降调|升调|变速|倍速`),
		regexp.MustCompile(`(?i)\bdemo\b|小样`),
		regexp.MustCompile(`(?i)\bexcerpt\b|\bclip\b|片段|剪辑`),
	}
)

// artistAliases maps a normalised stage name to the canonical name used on
// other platforms. Add an entry only after checking the same releases on the
// official catalogues; never strip prefixes generically, or different artists
// with similar names would be accepted.
var artistAliases = map[string]string{
	"zealot周星星": "周星星",
}

// DurationTolerance is the allowed difference, in seconds, between the
// expected length of a track and a candidate: 4% of the track, clamped to
// 5–12 seconds.
func DurationTolerance(expected int) int {
	return max(5, min(12, expected/25))
}

// DurationMatches reports whether an actual (probed) duration agrees with the
// expected catalogue duration. When expected is unknown, the result is
// authoritative: callers pass true only when the platform itself vouches that
// the stream is the full track.
func DurationMatches(expected int, actual float64, authoritative bool) bool {
	if actual <= 0 || math.IsInf(actual, 0) || math.IsNaN(actual) {
		return false
	}
	if expected <= 0 {
		return authoritative
	}
	return math.Abs(float64(expected)-actual) <= float64(DurationTolerance(expected))
}

// SameVersion reports whether both titles carry the same set of version markers.
func SameVersion(original, candidate string) bool {
	for _, pattern := range versionPatterns {
		if pattern.MatchString(original) != pattern.MatchString(candidate) {
			return false
		}
	}
	return true
}

// Compare reports whether candidate is the same recording as original.
func Compare(original, candidate Track) (Result, bool) {
	if !SameVersion(original.Title, candidate.Title) || !ArtistsMatch(original.Artist, candidate.Artist) {
		return Result{}, false
	}
	score := Similarity(cleanTitle(original.Title), cleanTitle(candidate.Title))
	if score < MinTitleScore {
		return Result{}, false
	}
	diff := 0
	if original.Duration > 0 && candidate.Duration > 0 {
		diff = abs(original.Duration - candidate.Duration)
		if diff > DurationTolerance(original.Duration) {
			return Result{}, false
		}
	}
	return Result{Score: score, DurationDiff: diff}, true
}

// ArtistsMatch reports whether the two artist strings share at least one
// artist. Platforms disagree on separators, ordering and "feat." notation for
// collaborations, so each side is split before comparing. An empty original
// artist matches anything.
func ArtistsMatch(original, candidate string) bool {
	if strings.TrimSpace(original) == "" {
		return true
	}
	if canonicalArtist(original) == canonicalArtist(candidate) {
		return true
	}
	for _, left := range artistSeparator.Split(original, -1) {
		for _, right := range artistSeparator.Split(candidate, -1) {
			if n := canonicalArtist(left); n != "" && n == canonicalArtist(right) {
				return true
			}
		}
	}
	return false
}

func canonicalArtist(artist string) string {
	name := Normalize(artist)
	if alias, ok := artistAliases[name]; ok {
		return alias
	}
	return name
}

func cleanTitle(title string) string {
	return Normalize(titleAnnotation.ReplaceAllString(title, ""))
}

// Normalize lower-cases s and keeps only letters, digits and Han characters.
// Ported from go-music-dl core.NormalizeText (AGPL-3.0).
func Normalize(s string) string {
	if s == "" {
		return ""
	}
	s = strings.ToLower(s)
	var b strings.Builder
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsNumber(r) || unicode.In(r, unicode.Han) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// Similarity is 1 − LevenshteinDistance / longer length, over runes.
// Ported from go-music-dl core.SimilarityScore (AGPL-3.0).
func Similarity(a, b string) float64 {
	if a == b {
		return 1
	}
	if a == "" || b == "" {
		return 0
	}
	maxLen := max(len([]rune(a)), len([]rune(b)))
	dist := levenshtein(a, b)
	if dist >= maxLen {
		return 0
	}
	return 1 - float64(dist)/float64(maxLen)
}

func levenshtein(a, b string) int {
	ra, rb := []rune(a), []rune(b)
	if len(ra) == 0 {
		return len(rb)
	}
	if len(rb) == 0 {
		return len(ra)
	}
	prev := make([]int, len(rb)+1)
	cur := make([]int, len(rb)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(ra); i++ {
		cur[0] = i
		for j := 1; j <= len(rb); j++ {
			cost := 1
			if ra[i-1] == rb[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev, cur = cur, prev
	}
	return prev[len(rb)]
}

func abs(x int) int {
	if x < 0 {
		return -x
	}
	return x
}

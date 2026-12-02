package plugin

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

const (
	idPrefix  = "plugin-"
	maxIDLen  = 48
	hashChars = 10
)

// IDFor derives the plugin ID from its platform name (spec §11.3): "plugin-"
// plus a slug of lower-case ASCII letters and digits, every other run of
// characters folded into a single "-" and trimmed from both ends. Slugs shorter
// than two characters fall back to the first ten hex digits of
// sha256(platform). The result is at most 48 characters long.
func IDFor(platform string) string {
	var b strings.Builder
	dash := false
	for i := 0; i < len(platform); i++ {
		c := platform[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if c >= 'a' && c <= 'z' || c >= '0' && c <= '9' {
			b.WriteByte(c)
			dash = false
			continue
		}
		// 非 ASCII 字母数字（含多字节 UTF-8 的每个字节）都折叠成一个 "-"。
		if !dash {
			b.WriteByte('-')
			dash = true
		}
	}
	slug := strings.Trim(b.String(), "-")
	if len(slug) < 2 {
		sum := sha256.Sum256([]byte(platform))
		slug = hex.EncodeToString(sum[:])[:hashChars]
	}
	id := idPrefix + slug
	if len(id) > maxIDLen {
		id = strings.TrimRight(id[:maxIDLen], "-")
	}
	return id
}

// validID reports whether id has the shape IDFor produces, so it can be used
// as a directory name without escaping the plugin directory.
func validID(id string) bool {
	if len(id) > maxIDLen || !strings.HasPrefix(id, idPrefix) {
		return false
	}
	slug := id[len(idPrefix):]
	if len(slug) < 2 || slug[0] == '-' || slug[len(slug)-1] == '-' {
		return false
	}
	prevDash := false
	for i := 0; i < len(slug); i++ {
		c := slug[i]
		switch {
		case c >= 'a' && c <= 'z' || c >= '0' && c <= '9':
			prevDash = false
		case c == '-' && !prevDash:
			prevDash = true
		default:
			return false
		}
	}
	return true
}

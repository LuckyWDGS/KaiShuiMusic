package plugin

import (
	"bytes"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/textproto"
	"net/url"
	"strconv"
	"strings"

	"github.com/LuckyWDGS/KaiShuiMusic/server/internal/provider"
)

// Plugin results arrive as the output of JSON.stringify run inside the VM, so
// a number's JSON text equals String(number) in JavaScript and every item's raw
// JSON equals JSON.stringify(item).

// subsetKeys are kept in Ext["item"] when the full item exceeds maxItemJSON.
var subsetKeys = []string{"id", "title", "artist", "album", "artwork", "duration"}

func parseSearch(providerID, raw string) (provider.SearchResult, error) {
	top, ok := object([]byte(raw))
	if !ok {
		return provider.SearchResult{}, errors.New("search: 返回值不是对象")
	}
	var data []json.RawMessage
	if d, ok := top["data"]; ok && !isNull(d) {
		if err := json.Unmarshal(d, &data); err != nil {
			return provider.SearchResult{}, errors.New("search: data 不是数组")
		}
	}
	tracks := make([]provider.Track, 0, min(len(data), maxSearchItems))
	for _, item := range data {
		if len(tracks) >= maxSearchItems {
			break
		}
		if t, ok := trackFromItem(providerID, item); ok {
			tracks = append(tracks, t)
		}
	}
	return provider.SearchResult{Tracks: tracks, End: truthy(top["isEnd"]) || len(data) == 0}, nil
}

// trackFromItem maps a MusicItem to a Track (spec §11.3). Items without a
// usable id are skipped.
func trackFromItem(providerID string, raw json.RawMessage) (provider.Track, bool) {
	m, ok := object(raw)
	if !ok {
		return provider.Track{}, false
	}
	id, ok := idString(m["id"])
	if !ok || id == "" {
		return provider.Track{}, false
	}
	t := provider.Track{
		ID:       id,
		Provider: providerID,
		Title:    textOf(m["title"]),
		Artist:   textOf(m["artist"]),
		Album:    textOf(m["album"]),
		Cover:    textOf(m["artwork"]),
		Duration: durationOf(m["duration"]),
	}
	ext := string(raw)
	if len(ext) > maxItemJSON {
		sub := make(map[string]json.RawMessage, len(subsetKeys))
		for _, k := range subsetKeys {
			if v, ok := m[k]; ok {
				sub[k] = v
			}
		}
		b, err := json.Marshal(sub)
		ext = string(b)
		if err != nil || len(ext) > maxItemJSON {
			ext = ""
		}
	}
	if ext != "" {
		t.Ext = map[string]string{ExtItem: ext}
	}
	return t, true
}

// itemJSON returns the musicItem to hand back to the plugin: Ext["item"] when
// it is a JSON object whose id still matches the track, otherwise an item
// rebuilt from the track's fields. Ext comes back from clients, so a mismatched
// id is ignored rather than letting it redirect the call to another song.
func itemJSON(t provider.Track) (raw string, fromExt bool) {
	if s := t.Ext[ExtItem]; s != "" && len(s) <= maxItemJSON {
		if m, ok := object([]byte(s)); ok {
			if id, ok := idString(m["id"]); ok && id == t.ID {
				return s, true
			}
		}
	}
	return rebuildItem(t), false
}

func rebuildItem(t provider.Track) string {
	m := map[string]any{"id": t.ID, "title": t.Title, "artist": t.Artist}
	if t.Album != "" {
		m["album"] = t.Album
	}
	if t.Cover != "" {
		m["artwork"] = t.Cover
	}
	if t.Duration > 0 {
		m["duration"] = t.Duration
	}
	b, _ := json.Marshal(m)
	return string(b)
}

// noStreamError reports a getMediaSource call that completed without a usable
// address. The message stays user-facing Chinese; errors.Is matches
// provider.ErrNoStream so the player treats it as definitive, not transient.
type noStreamError struct{ msg string }

func (e *noStreamError) Error() string { return e.msg }
func (e *noStreamError) Unwrap() error { return provider.ErrNoStream }

var (
	errNoStreamURL  = &noStreamError{"getMediaSource: 没有返回播放地址"}
	errBadStreamURL = &noStreamError{"getMediaSource: 播放地址必须是 http(s) URL"}
)

func parseStream(raw string) (provider.Stream, error) {
	m, ok := object([]byte(raw))
	if !ok {
		return provider.Stream{}, errNoStreamURL
	}
	addr := strings.TrimSpace(textOf(m["url"]))
	if addr == "" {
		return provider.Stream{}, errNoStreamURL
	}
	u, err := url.Parse(addr)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return provider.Stream{}, errBadStreamURL
	}
	header := http.Header{}
	if fields, ok := orderedObject(m["headers"]); ok {
		for _, f := range fields {
			name := strings.TrimSpace(f.key)
			value, ok := scalarText(f.value)
			if !ok || !allowedStreamHeader(name) || !validHeaderValue(value) {
				continue
			}
			header.Set(name, strings.TrimSpace(value))
		}
	}
	if ua, ok := scalarText(m["userAgent"]); ok && strings.TrimSpace(ua) != "" && validHeaderValue(ua) {
		header.Set("User-Agent", strings.TrimSpace(ua))
	}
	return provider.Stream{URL: addr, Header: header}, nil
}

func parseLyric(raw string) (provider.Lyric, error) {
	m, ok := object([]byte(raw))
	if !ok {
		// null / undefined：插件没有歌词。
		return provider.Lyric{}, nil
	}
	return provider.Lyric{LRC: stringOf(m["rawLrc"]), Translation: stringOf(m["translation"])}, nil
}

// allowedStreamHeader implements spec §11.4: only User-Agent, Referer, Origin,
// Cookie, Authorization and X-* survive; Host, Range, Connection and the like
// are set by the server.
func allowedStreamHeader(name string) bool {
	if !validHeaderName(name) {
		return false
	}
	switch c := textproto.CanonicalMIMEHeaderKey(name); c {
	case "User-Agent", "Referer", "Origin", "Cookie", "Authorization":
		return true
	default:
		return strings.HasPrefix(c, "X-") && len(c) > 2
	}
}

func validHeaderName(name string) bool {
	if name == "" {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' {
			continue
		}
		if !strings.ContainsRune("!#$%&'*+-.^_`|~", rune(c)) {
			return false
		}
	}
	return true
}

func validHeaderValue(v string) bool {
	if len(v) > 8<<10 {
		return false
	}
	for i := 0; i < len(v); i++ {
		if c := v[i]; c < 0x20 && c != '\t' || c == 0x7f {
			return false
		}
	}
	return true
}

func object(raw []byte) (map[string]json.RawMessage, bool) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] != '{' {
		return nil, false
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil || m == nil {
		return nil, false
	}
	return m, true
}

type field struct {
	key   string
	value json.RawMessage
}

// orderedObject decodes a JSON object keeping key order, so duplicate header
// names (differing only in case) resolve deterministically: the later wins.
func orderedObject(raw json.RawMessage) ([]field, bool) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] != '{' {
		return nil, false
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	if _, err := dec.Token(); err != nil {
		return nil, false
	}
	var out []field
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil, false
		}
		key, ok := tok.(string)
		if !ok {
			return nil, false
		}
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return nil, false
		}
		out = append(out, field{key, v})
	}
	return out, true
}

func isNull(raw json.RawMessage) bool {
	return string(bytes.TrimSpace(raw)) == "null"
}

// idString is String(id) for string and numeric ids.
func idString(raw json.RawMessage) (string, bool) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return "", false
	}
	switch c := raw[0]; {
	case c == '"':
		var s string
		if json.Unmarshal(raw, &s) != nil {
			return "", false
		}
		return s, true
	case c == '-' || c >= '0' && c <= '9':
		var n json.Number
		if json.Unmarshal(raw, &n) != nil {
			return "", false
		}
		return n.String(), true
	}
	return "", false
}

// scalarText converts JSON strings, numbers and booleans to text.
func scalarText(raw json.RawMessage) (string, bool) {
	if s, ok := idString(raw); ok {
		return s, true
	}
	switch string(bytes.TrimSpace(raw)) {
	case "true":
		return "true", true
	case "false":
		return "false", true
	}
	return "", false
}

// textOf returns strings and numbers as text, anything else as "".
func textOf(raw json.RawMessage) string {
	s, _ := idString(raw)
	return strings.TrimSpace(s)
}

// stringOf returns a JSON string's value, anything else as "".
func stringOf(raw json.RawMessage) string {
	var s string
	if len(raw) == 0 || json.Unmarshal(raw, &s) != nil {
		return ""
	}
	return s
}

// durationOf rounds seconds; values outside 1–86400 become 0 (unknown).
func durationOf(raw json.RawMessage) int {
	s, ok := idString(raw)
	if !ok {
		return 0
	}
	f, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	if err != nil || math.IsNaN(f) {
		return 0
	}
	r := math.Round(f)
	if r < 1 || r > 86400 {
		return 0
	}
	return int(r)
}

// truthy applies JavaScript ToBoolean to a JSON value.
func truthy(raw json.RawMessage) bool {
	s := string(bytes.TrimSpace(raw))
	switch s {
	case "", "null", "false", `""`:
		return false
	case "true":
		return true
	}
	if s[0] == '-' || s[0] >= '0' && s[0] <= '9' {
		f, err := strconv.ParseFloat(s, 64)
		return err == nil && f != 0
	}
	return true
}

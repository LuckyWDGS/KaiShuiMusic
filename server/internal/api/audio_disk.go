package api

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/guohuiyuan/go-music-dl/core"
)

const audioHeaderSize = 1024

// audioFileCache only contains complete streams previously verified as full songs.
// A fixed header and the audio bytes are committed together with one rename.
type audioFileCache struct {
	mu           sync.Mutex
	dir          string
	maxBytes     int64
	maxFileBytes int64
	maxAge       time.Duration
	bytes        int64
	reserved     int64
	entries      map[string]*audioFileEntry
	writing      map[string]*audioFileWriter
	captures     map[string]*audioCapture // pending captures, before the first flushed audio bytes
}

type audioFileMetadata struct {
	Type    string    `json:"type"`
	Size    int64     `json:"size"`
	Created time.Time `json:"created"`
	// Source is the song source of the cache key, so every entry of a deleted
	// plugin can be found (the file name is a hash of the key). Entries
	// written by older builds have none; they predate plugin sources.
	Source string `json:"source,omitempty"`
}

// cacheKeySource returns the song source a stream cache key belongs to.
func cacheKeySource(key string) string {
	source, _, _ := strings.Cut(key, ":")
	return source
}

type audioFileEntry struct {
	audioFileMetadata
	access  time.Time
	readers int
	invalid bool
}

func newAudioFileCache(dir string) *audioFileCache {
	c := &audioFileCache{dir: dir, maxBytes: 256 << 20, maxFileBytes: 64 << 20, maxAge: 7 * 24 * time.Hour,
		entries: make(map[string]*audioFileEntry), writing: make(map[string]*audioFileWriter), captures: make(map[string]*audioCapture)}
	if dir == "" || os.MkdirAll(dir, 0o700) != nil {
		c.dir = ""
		return c
	}
	files, _ := os.ReadDir(dir)
	for _, entry := range files {
		name := entry.Name()
		if !entry.IsDir() && strings.HasPrefix(name, ".pending-") {
			// Interrupted writes never become valid entries. Removing an orphan
			// may fail for another running instance; its stream remains unaffected.
			_ = os.Remove(filepath.Join(dir, name))
			continue
		}
		if entry.IsDir() || !strings.HasSuffix(name, ".audio") || len(name) != 64+len(".audio") {
			continue
		}
		key := strings.TrimSuffix(name, ".audio")
		if _, err := hex.DecodeString(key); err != nil {
			continue
		}
		path := filepath.Join(dir, name)
		file, err := os.Open(path)
		if err != nil {
			continue
		}
		info, statErr := file.Stat()
		metadata, ok := readAudioMetadata(file)
		_ = file.Close()
		if statErr != nil || !ok || metadata.Size <= 0 || metadata.Size > c.maxFileBytes || info.Size() != metadata.Size+audioHeaderSize || time.Since(metadata.Created) > c.maxAge {
			_ = os.Remove(path)
			continue
		}
		c.entries[key] = &audioFileEntry{audioFileMetadata: metadata, access: info.ModTime()}
		c.bytes += metadata.Size + audioHeaderSize
	}
	c.trimLocked(0)
	return c
}

func audioFileKey(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

func readAudioMetadata(file *os.File) (audioFileMetadata, bool) {
	var metadata audioFileMetadata
	header := make([]byte, audioHeaderSize)
	if _, err := io.ReadFull(file, header); err != nil || string(header[:8]) != "KSAUD001" {
		return metadata, false
	}
	n := int(binary.BigEndian.Uint32(header[8:12]))
	if n <= 0 || n > audioHeaderSize-12 || json.Unmarshal(header[12:12+n], &metadata) != nil {
		return metadata, false
	}
	// Entries are served with their stored type. One written by an older build
	// may carry the upstream value verbatim: parameters are dropped, and a value
	// that is not a single listed audio type ("audio/mpeg, text/html") drops
	// the entry.
	mediaType, _, err := mime.ParseMediaType(metadata.Type)
	if err != nil || !streamAudioTypes[mediaType] {
		return metadata, false
	}
	metadata.Type = mediaType
	return metadata, !metadata.Created.IsZero()
}

// serve opens the file while holding the index lock, so an eviction cannot race
// between lookup and open. Active readers are excluded from eviction.
func (c *audioFileCache) serve(w http.ResponseWriter, r *http.Request, key string) bool {
	if c == nil || c.dir == "" {
		return false
	}
	hash := audioFileKey(key)
	c.mu.Lock()
	entry := c.entries[hash]
	if entry == nil {
		c.mu.Unlock()
		return false
	}
	path := filepath.Join(c.dir, hash+".audio")
	if entry.invalid || time.Since(entry.Created) > c.maxAge {
		c.removeLocked(hash)
		c.mu.Unlock()
		return false
	}
	file, err := os.Open(path)
	if err != nil {
		c.removeLocked(hash)
		c.mu.Unlock()
		return false
	}
	entry.readers++
	entry.access = time.Now()
	_ = os.Chtimes(path, entry.access, entry.access)
	c.mu.Unlock()
	defer func() {
		_ = file.Close()
		c.mu.Lock()
		entry.readers--
		if entry.invalid {
			c.removeLocked(hash)
		}
		c.mu.Unlock()
	}()
	setStreamSecurityHeaders(w.Header())
	w.Header().Set("Content-Type", entry.Type)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Audio-Cache", "HIT")
	http.ServeContent(w, r, "", time.Time{}, io.NewSectionReader(file, audioHeaderSize, entry.Size))
	return true
}

func (c *audioFileCache) has(key string) bool {
	if c == nil || c.dir == "" {
		return false
	}
	hash := audioFileKey(key)
	c.mu.Lock()
	defer c.mu.Unlock()
	entry := c.entries[hash]
	if entry == nil {
		return false
	}
	info, err := os.Stat(filepath.Join(c.dir, hash+".audio"))
	if entry.invalid || time.Since(entry.Created) > c.maxAge || err != nil || info.Size() != entry.Size+audioHeaderSize {
		entry.invalid = true
		c.removeLocked(hash)
		return false
	}
	return true
}

// A failed browser decode invalidates the disk copy as well as an unfinished
// writer. Readers already using the file can finish, then its handle is removed.
func (c *audioFileCache) invalidate(key string) {
	if c == nil || c.dir == "" {
		return
	}
	hash := audioFileKey(key)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.discardLocked(hash)
	if writer := c.writing[hash]; writer != nil {
		writer.invalid.Store(true)
	}
	if capture := c.captures[hash]; capture != nil {
		capture.invalid.Store(true)
	}
}

// purgeSource drops every entry of source and stops its unfinished writes and
// pending captures from being committed. Readers already using a file finish
// first, then it is removed.
func (c *audioFileCache) purgeSource(source string) {
	if c == nil || c.dir == "" || source == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for hash, entry := range c.entries {
		if entry.Source == source {
			c.discardLocked(hash)
		}
	}
	for _, writer := range c.writing {
		if writer.source == source {
			writer.invalid.Store(true)
		}
	}
	for _, capture := range c.captures {
		if capture.source == source {
			capture.invalid.Store(true)
		}
	}
}

// discardLocked invalidates the entry at hash. A file still being read is
// removed only when its last reader ends, which never happens if the process
// exits first; its magic is overwritten now (readers start past the header), so
// the next start drops it as corrupt instead of loading it again.
func (c *audioFileCache) discardLocked(hash string) {
	entry := c.entries[hash]
	if entry == nil {
		return
	}
	entry.invalid = true
	if c.removeLocked(hash) {
		return
	}
	if file, err := os.OpenFile(filepath.Join(c.dir, hash+".audio"), os.O_WRONLY, 0); err == nil {
		_, _ = file.WriteAt(make([]byte, 8), 0)
		_ = file.Close()
	}
}

func (c *audioFileCache) removeLocked(key string) bool {
	entry := c.entries[key]
	if entry == nil || entry.readers > 0 {
		return false
	}
	if err := os.Remove(filepath.Join(c.dir, key+".audio")); err != nil && !os.IsNotExist(err) {
		return false
	}
	delete(c.entries, key)
	c.bytes -= entry.Size + audioHeaderSize
	return true
}

func (c *audioFileCache) trimLocked(extra int64) bool {
	keys := make([]string, 0, len(c.entries))
	for key := range c.entries {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool { return c.entries[keys[i]].access.Before(c.entries[keys[j]].access) })
	for _, key := range keys {
		if c.bytes+c.reserved+extra <= c.maxBytes {
			return true
		}
		c.removeLocked(key)
	}
	return c.bytes+c.reserved+extra <= c.maxBytes
}

type audioFileWriter struct {
	cache    *audioFileCache
	key      string
	source   string
	file     *os.File
	path     string
	mime     string
	expected int64
	reserved int64
	size     int64
	prefix   []byte
	disabled bool
	invalid  atomic.Bool
	capture  *audioCapture
}

// A capture reserves a writer slot without touching the filesystem. Registering
// it before proof authorization makes invalidate cover the first-byte/begin gap.
// Pending captures and actual writers share the same two-slot bound.
type audioCapture struct {
	cache   *audioFileCache
	key     string
	source  string
	address string
	invalid atomic.Bool
	valid   func() bool
	guard   func(func()) bool
}

func (c *audioFileCache) capture(key, address string) *audioCapture {
	if c == nil || c.dir == "" || address == "" {
		return nil
	}
	hash := audioFileKey(key)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries[hash] != nil || c.writing[hash] != nil || c.captures[hash] != nil || len(c.writing)+len(c.captures) >= 2 {
		return nil
	}
	capture := &audioCapture{cache: c, key: hash, source: cacheKeySource(key), address: address}
	c.captures[hash] = capture
	return capture
}

func (capture *audioCapture) authorized() bool {
	return capture != nil && !capture.invalid.Load() && capture.valid != nil && capture.valid()
}

func (capture *audioCapture) release() {
	if capture == nil {
		return
	}
	c := capture.cache
	c.mu.Lock()
	defer c.mu.Unlock()
	capture.invalid.Store(true)
	if c.captures[capture.key] == capture {
		delete(c.captures, capture.key)
	}
}

func (capture *audioCapture) begin(contentType string, expected int64) *audioFileWriter {
	if capture == nil {
		return nil
	}
	c := capture.cache
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.captures[capture.key] != capture || capture.invalid.Load() {
		return nil
	}
	return c.beginLocked(capture.key, capture.source, contentType, expected, capture)
}

func (c *audioFileCache) begin(key, contentType string, expected int64) *audioFileWriter {
	if c == nil || c.dir == "" || expected > c.maxFileBytes {
		return nil
	}
	hash := audioFileKey(key)
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.beginLocked(hash, cacheKeySource(key), contentType, expected, nil)
}

func (c *audioFileCache) beginLocked(hash, source, contentType string, expected int64, capture *audioCapture) *audioFileWriter {
	if expected > c.maxFileBytes || c.entries[hash] != nil || c.writing[hash] != nil {
		return nil
	}
	if capture == nil && (c.captures[hash] != nil || len(c.writing)+len(c.captures) >= 2) {
		return nil
	}
	reserve := expected
	if reserve <= 0 {
		reserve = c.maxFileBytes
	}
	reserve += audioHeaderSize
	if !c.trimLocked(reserve) {
		return nil
	}
	file, err := os.CreateTemp(c.dir, ".pending-*")
	if err != nil {
		return nil
	}
	if _, err = file.Write(make([]byte, audioHeaderSize)); err != nil {
		_ = file.Close()
		_ = os.Remove(file.Name())
		return nil
	}
	writer := &audioFileWriter{cache: c, key: hash, source: source, file: file, path: file.Name(), mime: contentType, expected: expected, reserved: reserve, capture: capture}
	c.writing[hash] = writer
	if capture != nil {
		delete(c.captures, hash)
	}
	c.reserved += reserve
	return writer
}

// Disk write failure never interrupts the network stream. Disk capacity and the
// number of unfinished files are bounded independently of client concurrency.
func (w *audioFileWriter) Write(data []byte) (int, error) {
	if w == nil || w.disabled || w.invalid.Load() || (w.capture != nil && !w.capture.authorized()) {
		return len(data), nil
	}
	if w.size+int64(len(data)) > w.cache.maxFileBytes || (w.expected > 0 && w.size+int64(len(data)) > w.expected) {
		w.disabled = true
		return len(data), nil
	}
	if len(w.prefix) < 512 {
		w.prefix = append(w.prefix, data[:min(512-len(w.prefix), len(data))]...)
	}
	n, err := w.file.Write(data)
	w.size += int64(n)
	if err != nil || n != len(data) {
		w.disabled = true
	}
	return len(data), nil
}

func (w *audioFileWriter) finish(complete bool) {
	if w == nil {
		return
	}
	c := w.cache
	defer func() {
		_ = w.file.Close()
		_ = os.Remove(w.path)
		c.mu.Lock()
		delete(c.writing, w.key)
		c.reserved -= w.reserved
		c.mu.Unlock()
	}()
	if !complete || w.disabled || w.invalid.Load() || (w.capture != nil && !w.capture.authorized()) || w.size == 0 || (w.expected > 0 && w.size != w.expected) || core.DetectAudioExtBySignature(w.prefix) == "" {
		return
	}
	metadata := audioFileMetadata{Type: w.mime, Size: w.size, Created: time.Now(), Source: w.source}
	if !streamAudioTypes[metadata.Type] {
		metadata.Type = core.AudioMimeByExt(core.DetectAudioExt(w.prefix))
	}
	data, err := json.Marshal(metadata)
	if err != nil || len(data) > audioHeaderSize-12 {
		return
	}
	header := make([]byte, audioHeaderSize)
	copy(header, "KSAUD001")
	binary.BigEndian.PutUint32(header[8:12], uint32(len(data)))
	copy(header[12:], data)
	if _, err := w.file.WriteAt(header, 0); err != nil || w.file.Close() != nil {
		return
	}
	commit := func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		if w.invalid.Load() || (w.capture != nil && w.capture.invalid.Load()) || c.entries[w.key] != nil || os.Rename(w.path, filepath.Join(c.dir, w.key+".audio")) != nil {
			return
		}
		c.entries[w.key] = &audioFileEntry{audioFileMetadata: metadata, access: metadata.Created}
		c.bytes += metadata.Size + audioHeaderSize
	}
	if w.capture != nil {
		if w.capture.guard != nil {
			w.capture.guard(commit)
		}
	} else {
		commit()
	}
}

func (c *audioFileCache) store(key, contentType string, data []byte) {
	writer := c.begin(key, contentType, int64(len(data)))
	if writer == nil {
		return
	}
	_, _ = writer.Write(data)
	writer.finish(true)
}

// A 206 response is complete only if it spans every byte of the object.
func completeAudioResponse(resp *http.Response) (int64, bool) {
	if resp.StatusCode == http.StatusOK {
		return resp.ContentLength, true
	}
	if resp.StatusCode != http.StatusPartialContent {
		return 0, false
	}
	var start, end, total int64
	_, err := fmt.Sscanf(resp.Header.Get("Content-Range"), "bytes %d-%d/%d", &start, &end, &total)
	return total, err == nil && start == 0 && total > 0 && end == total-1 && (resp.ContentLength < 0 || resp.ContentLength == total)
}

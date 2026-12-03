// Package api 提供给前端（PC / 手机 / 电视）的 JSON 接口。
// 所有端共用同一套接口，前端只负责界面差异。
package api

import (
	"encoding/json"
	"errors"
	"io/fs"
	"log"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/LuckyWDGS/KaiShuiMusic/server/internal/library"
	"github.com/LuckyWDGS/KaiShuiMusic/server/internal/music"
	"github.com/LuckyWDGS/KaiShuiMusic/server/internal/plugin"
	"github.com/guohuiyuan/go-music-dl/core"
	"github.com/guohuiyuan/music-lib/model"
)

// Version 由构建脚本按仓库根目录的 VERSION 文件写入
var Version = "dev"

type Server struct {
	music     *music.Service
	lib       *library.Store
	static    fs.FS
	dataDir   string
	audio     *audioCache
	diskAudio *audioFileCache
	covers    *coverFetcher
	plugins   *plugin.Manager // 为 nil 时插件接口返回空列表，安装等操作不可用
}

// New 组装接口服务。plugins 可以为 nil。
func New(svc *music.Service, lib *library.Store, static fs.FS, dataDir string, plugins *plugin.Manager) *Server {
	return &Server{music: svc, lib: lib, static: static, dataDir: dataDir, audio: newAudioCache(6),
		diskAudio: newAudioFileCache(filepath.Join(dataDir, "data", "cache", "audio-v2")),
		covers:    newCoverFetcher(), plugins: plugins}
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /api/ping", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"ok": true, "version": Version, "playback": "verified-stream-v2"})
	})
	mux.HandleFunc("GET /api/sources", s.handleSources)

	// 推荐 / 音乐馆
	mux.HandleFunc("GET /api/home", s.handleHome)
	mux.HandleFunc("GET /api/feed", s.handleFeed)
	mux.HandleFunc("GET /api/stations", s.handleStations)
	mux.HandleFunc("GET /api/station", s.handleStation)
	mux.HandleFunc("GET /api/categories", s.handleCategories)
	mux.HandleFunc("GET /api/category_playlists", s.handleCategoryPlaylists)
	mux.HandleFunc("GET /api/toplists", s.handleTopLists)
	mux.HandleFunc("GET /api/detail", s.handleDetail)
	mux.HandleFunc("GET /api/search", s.handleSearch)

	// 播放
	mux.HandleFunc("POST /api/resolve", s.handleResolve)
	mux.HandleFunc("POST /api/lyric", s.handleLyric)
	mux.HandleFunc("GET /api/stream", s.handleStream)
	mux.HandleFunc("GET /api/cover", s.handleCover)

	// 我的（本地音乐库，无需登录）
	mux.HandleFunc("GET /api/library", s.handleLibrary)
	mux.HandleFunc("POST /api/library/like", s.handleLike)
	mux.HandleFunc("POST /api/library/history", s.handleHistory)
	mux.HandleFunc("DELETE /api/library/history", s.handleClearHistory)
	mux.HandleFunc("POST /api/library/playlist", s.handleSavePlaylist)
	mux.HandleFunc("POST /api/library/created", s.handleCreatePlaylist)
	mux.HandleFunc("DELETE /api/library/created/{id}", s.handleDeletePlaylist)
	mux.HandleFunc("POST /api/library/created/{id}/songs", s.handlePlaylistSong)

	// 下载 / 本地文件
	mux.HandleFunc("POST /api/download", s.handleDownload)
	mux.HandleFunc("GET /api/downloads", s.handleDownloads)
	mux.HandleFunc("GET /api/downloads/file", s.handleLocalFile)
	mux.HandleFunc("POST /api/downloads/open", s.handleOpenFolder)

	mux.HandleFunc("GET /api/settings", s.handleGetSettings)
	mux.HandleFunc("POST /api/settings", s.handleSaveSettings)

	// 插件（安装、删除、启停只接受本机请求）
	mux.HandleFunc("GET /api/plugins", s.handleListPlugins)
	mux.HandleFunc("POST /api/plugins", s.handleInstallPlugin)
	mux.HandleFunc("DELETE /api/plugins/{id}", s.handleRemovePlugin)
	mux.HandleFunc("POST /api/plugins/{id}/enabled", s.handleSetPluginEnabled)

	mux.Handle("/", s.spaHandler())
	return withCORS(mux)
}

// ---------- 推荐 / 音乐馆 ----------

func (s *Server) handleSources(w http.ResponseWriter, r *http.Request) {
	type src struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	list := func(ids []string) []src {
		out := make([]src, 0, len(ids))
		for _, id := range ids {
			out = append(out, src{id, core.GetSourceDescription(id)})
		}
		return out
	}
	// 已启用且可搜索的插件参与歌曲搜索，排在内置平台之后（与默认搜索顺序一致）。
	plugins := []src{}
	for _, info := range s.music.PluginSearchSources() {
		plugins = append(plugins, src{info.ID, info.Name})
	}
	writeJSON(w, map[string]any{
		"song":     append(list(music.DefaultSongSources), plugins...),
		"plugins":  plugins,
		"playlist": list(music.DefaultPlaylistSources),
		"album":    list(music.DefaultAlbumSources),
		"toplist":  list(music.TopListSources),
		"all":      list(core.GetAllSourceNames()),
	})
}

func (s *Server) handleHome(w http.ResponseWriter, r *http.Request) {
	home, err := s.music.Home()
	respond(w, home, err)
}

func (s *Server) handleFeed(w http.ResponseWriter, r *http.Request) {
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	songs, err := s.music.Feed(page)
	if err == nil && page <= 1 {
		s.prioritizeCachedAudio(songs)
	}
	respond(w, songs, err)
}

func (s *Server) handleStations(w http.ResponseWriter, r *http.Request) {
	st, err := s.music.Stations()
	respond(w, st, err)
}

func (s *Server) handleStation(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	songs, err := s.music.StationSongs(q.Get("kind"), q.Get("id"))
	if err == nil {
		s.prioritizeCachedAudio(songs)
	}
	respond(w, songs, err)
}

func (s *Server) handleCategories(w http.ResponseWriter, r *http.Request) {
	cats, err := s.music.Categories(queryOr(r, "source", music.FeedSource))
	respond(w, cats, err)
}

func (s *Server) handleCategoryPlaylists(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	page, _ := strconv.Atoi(q.Get("page"))
	pls, err := s.music.CategoryPlaylists(queryOr(r, "source", music.FeedSource), q.Get("id"), page)
	respond(w, pls, err)
}

func (s *Server) handleTopLists(w http.ResponseWriter, r *http.Request) {
	lists, err := s.music.TopLists(queryOr(r, "source", music.FeedSource))
	respond(w, lists, err)
}

func (s *Server) handleDetail(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if q.Get("source") == "" || q.Get("id") == "" {
		writeError(w, http.StatusBadRequest, "缺少参数")
		return
	}
	songs, err := s.music.Detail(queryOr(r, "kind", "playlist"), q.Get("source"), q.Get("id"))
	respond(w, songs, err)
}

func (s *Server) handleSearch(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	var sources []string
	if v := strings.TrimSpace(q.Get("sources")); v != "" {
		sources = strings.Split(v, ",")
	}
	// 每个平台返回后立刻写出一行 JSON，前端边收边显示，不用等最慢的平台
	started := false
	enc := json.NewEncoder(w)
	rc := http.NewResponseController(w)
	start := func() {
		if !started {
			started = true
			w.Header().Set("Content-Type", "application/x-ndjson; charset=utf-8")
		}
	}
	err := s.music.Search(r.Context(), q.Get("q"), queryOr(r, "type", "song"), sources, func(c music.SearchChunk) {
		start()
		if err := enc.Encode(c); err == nil {
			_ = rc.Flush()
		}
	})
	if err != nil && !started && r.Context().Err() == nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	start()
}

// ---------- 播放 ----------

func (s *Server) handleResolve(w http.ResponseWriter, r *http.Request) {
	var request struct {
		model.Song
		Failed *model.Song `json:"failed,omitempty"`
	}
	if !readJSON(w, r, &request) {
		return
	}
	if request.Failed == nil {
		if candidate, ok := s.cachedPlayback(request.Song); ok {
			w.Header().Set("X-Audio-Cache", "HIT")
			writeJSON(w, music.Resolved{Song: candidate, Switched: candidate.Source != request.Source || candidate.ID != request.ID,
				ExpiresAt: time.Now().Add(3 * time.Minute).UnixMilli()})
			return
		}
	} else {
		// 解码失败时同时忘记本地音频，刷新后不能再次读到同一份坏文件。
		s.music.RevokePlaybackProof(*request.Failed)
		s.diskAudio.invalidate(streamCacheKey(*request.Failed))
		s.audio.invalidate(streamCacheKey(*request.Failed))
	}
	res, err := s.music.ResolveContext(r.Context(), request.Song, request.Failed)
	respondPlayback(w, res, err)
}

// A busy/timed-out provider does not prove that a track has no full source.
// Let clients retry it without retaining an "unavailable song" entry.
func respondPlayback(w http.ResponseWriter, v any, err error) {
	if err != nil && music.IsPlaybackTransient(err) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusServiceUnavailable)
		_ = json.NewEncoder(w).Encode(map[string]any{"error": "音源暂时不可用，请稍后重试", "retryable": true})
		return
	}
	respond(w, v, err)
}

// 磁盘只接收已确认完整的音频。命中后无需重新联网检查已过期的播放 URL。
func (s *Server) cachedPlayback(original model.Song) (model.Song, bool) {
	if original.Source == "" || original.ID == "" {
		return model.Song{}, false
	}
	if s.diskAudio.has(streamCacheKey(original)) {
		original.URL = ""
		return original, true
	}
	if s.music != nil {
		if candidate, ok := s.music.CachedCandidate(original); ok && s.diskAudio.has(streamCacheKey(candidate)) {
			candidate.URL = ""
			return candidate, true
		}
	}
	return model.Song{}, false
}

func (s *Server) prioritizeCachedAudio(songs []model.Song) {
	for i, song := range songs {
		if _, ok := s.cachedPlayback(song); ok {
			songs[0], songs[i] = songs[i], songs[0]
			return
		}
	}
}

func (s *Server) handleLyric(w http.ResponseWriter, r *http.Request) {
	var song model.Song
	if !readJSON(w, r, &song) {
		return
	}
	writeJSON(w, map[string]string{"lyric": s.music.Lyric(&song)})
}

func (s *Server) handleCover(w http.ResponseWriter, r *http.Request) {
	u := strings.TrimSpace(r.URL.Query().Get("url"))
	if u == "" {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	data, contentType, err := s.covers.fetch(r.Context(), u, r.URL.Query().Get("source"))
	if errors.Is(err, errCoverBlocked) {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	if err != nil {
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	// 封面以应用自己的源返回，地址又来自查询串：即使上游伪装成图片，被直接打开
	// 时也不能执行脚本或加载其它资源。
	w.Header().Set("Content-Security-Policy", "default-src 'none'; img-src 'self' data:; style-src 'unsafe-inline'; sandbox")
	w.Header().Set("Content-Disposition", `inline; filename="cover"`)
	w.Header().Set("Cache-Control", "public, max-age=86400")
	_, _ = w.Write(data)
}

// ---------- 我的 ----------

func (s *Server) handleLibrary(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, s.lib.Snapshot())
}

func (s *Server) handleLike(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Song  model.Song `json:"song"`
		Liked bool       `json:"liked"`
	}
	if !readJSON(w, r, &body) {
		return
	}
	data, err := s.lib.SetLike(body.Song, body.Liked)
	respond(w, data, err)
}

func (s *Server) handleHistory(w http.ResponseWriter, r *http.Request) {
	var song model.Song
	if !readJSON(w, r, &song) {
		return
	}
	data, err := s.lib.AddHistory(song)
	respond(w, data, err)
}

func (s *Server) handleClearHistory(w http.ResponseWriter, r *http.Request) {
	data, err := s.lib.ClearHistory()
	respond(w, data, err)
}

func (s *Server) handleSavePlaylist(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Playlist library.SavedPlaylist `json:"playlist"`
		Saved    bool                  `json:"saved"`
	}
	if !readJSON(w, r, &body) {
		return
	}
	data, err := s.lib.SetPlaylist(body.Playlist, body.Saved)
	respond(w, data, err)
}

func (s *Server) handleCreatePlaylist(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name string `json:"name"`
	}
	if !readJSON(w, r, &body) {
		return
	}
	data, err := s.lib.CreatePlaylist(body.Name)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, data)
}

func (s *Server) handleDeletePlaylist(w http.ResponseWriter, r *http.Request) {
	data, err := s.lib.DeletePlaylist(r.PathValue("id"))
	respond(w, data, err)
}

func (s *Server) handlePlaylistSong(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Song model.Song `json:"song"`
		Add  bool       `json:"add"`
	}
	if !readJSON(w, r, &body) {
		return
	}
	data, err := s.lib.SetPlaylistSong(r.PathValue("id"), body.Song, body.Add)
	if err != nil {
		writeError(w, http.StatusNotFound, err.Error())
		return
	}
	writeJSON(w, data)
}

// ---------- 下载 ----------

var audioExts = map[string]bool{".mp3": true, ".flac": true, ".m4a": true, ".ogg": true, ".wav": true, ".aac": true, ".wma": true}

func (s *Server) downloadDir() string {
	return core.DownloadDirOrDefault(core.GetWebSettings().DownloadDir)
}

func (s *Server) handleDownload(w http.ResponseWriter, r *http.Request) {
	var song model.Song
	if !readJSON(w, r, &song) {
		return
	}
	// 先解析可播放音源，保证下载到的是完整歌曲而不是试听片段
	if res, err := s.music.Resolve(song); err == nil {
		song = res.Song
	}
	if music.IsPluginSource(song.Source) {
		writeError(w, http.StatusBadRequest, "插件来源暂不支持下载")
		return
	}
	settings := core.GetWebSettings()
	dedup, _ := core.LoadDownloadDedupSet()
	result, err := core.DownloadWithDedupCheckWithTemplate(&song, s.downloadDir(), true, true, settings.DownloadFilenameTemplate, dedup)
	if err != nil {
		writeError(w, http.StatusBadGateway, "下载失败: "+err.Error())
		return
	}
	writeJSON(w, map[string]any{"filename": result.Filename, "skipped": result.Skipped, "warning": result.Warning})
}

type localFile struct {
	Name    string `json:"name"`
	Size    int64  `json:"size"`
	ModTime int64  `json:"mtime"`
}

func (s *Server) handleDownloads(w http.ResponseWriter, r *http.Request) {
	dir := s.downloadDir()
	files := []localFile{}
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !audioExts[strings.ToLower(filepath.Ext(p))] {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		rel, _ := filepath.Rel(dir, p)
		files = append(files, localFile{Name: filepath.ToSlash(rel), Size: info.Size(), ModTime: info.ModTime().Unix()})
		return nil
	})
	sort.Slice(files, func(i, j int) bool { return files[i].ModTime > files[j].ModTime })
	writeJSON(w, map[string]any{"dir": dir, "files": files})
}

func (s *Server) handleLocalFile(w http.ResponseWriter, r *http.Request) {
	dir, _ := filepath.Abs(s.downloadDir())
	p, _ := filepath.Abs(filepath.Join(dir, filepath.FromSlash(r.URL.Query().Get("name"))))
	if !strings.HasPrefix(p, dir+string(filepath.Separator)) || !audioExts[strings.ToLower(filepath.Ext(p))] {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	http.ServeFile(w, r, p)
}

func (s *Server) handleOpenFolder(w http.ResponseWriter, r *http.Request) {
	if !localOnly(r) {
		writeError(w, http.StatusForbidden, "只能在运行服务的电脑上打开文件夹")
		return
	}
	if !requireJSON(w, r) {
		return
	}
	dir, _ := filepath.Abs(s.downloadDir())
	_ = os.MkdirAll(dir, 0o755)
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		cmd = exec.Command("explorer", dir)
	case "darwin":
		cmd = exec.Command("open", dir)
	default:
		cmd = exec.Command("xdg-open", dir)
	}
	_ = cmd.Start()
	writeJSON(w, map[string]string{"dir": dir})
}

// ---------- 设置 ----------

func (s *Server) handleGetSettings(w http.ResponseWriter, r *http.Request) {
	dir, _ := filepath.Abs(s.downloadDir())
	writeJSON(w, map[string]any{"downloadDir": dir, "dataDir": s.dataDir, "version": Version})
}

// 设置只允许在运行服务的电脑上修改：服务版开放局域网后，同网段设备不能
// 把下载目录改到任意位置。
func (s *Server) handleSaveSettings(w http.ResponseWriter, r *http.Request) {
	if !localOnly(r) {
		writeError(w, http.StatusForbidden, "只能在运行服务的电脑上修改设置")
		return
	}
	if !requireJSON(w, r) {
		return
	}
	var body struct {
		DownloadDir string `json:"downloadDir"`
	}
	if !readJSON(w, r, &body) {
		return
	}
	dir := strings.TrimSpace(body.DownloadDir)
	if dir != "" {
		if !filepath.IsAbs(dir) {
			writeError(w, http.StatusBadRequest, "下载目录必须是完整路径")
			return
		}
		dir = filepath.Clean(dir)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			writeError(w, http.StatusBadRequest, "无法创建下载目录: "+err.Error())
			return
		}
	}
	settings := core.GetWebSettings()
	settings.DownloadDir = dir
	if err := core.SaveWebSettings(settings); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.handleGetSettings(w, r)
}

// ---------- 静态文件 ----------

// spaHandler 提供前端页面；找不到的路径回退到 index.html，交给前端路由处理。
func (s *Server) spaHandler() http.Handler {
	fileServer := http.FileServerFS(s.static)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/") {
			writeError(w, http.StatusNotFound, "not found")
			return
		}
		name := strings.TrimPrefix(path.Clean(r.URL.Path), "/")
		if name == "" {
			name = "index.html"
		}
		if _, err := fs.Stat(s.static, name); err != nil {
			r = r.Clone(r.Context())
			r.URL.Path = "/"
			name = "index.html"
		}
		if name == "index.html" {
			w.Header().Set("Cache-Control", "no-cache")
		} else if strings.HasPrefix(name, "assets/") {
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		}
		fileServer.ServeHTTP(w, r)
	})
}

// ---------- 工具 ----------

// withCORS 只放行本机和局域网来源的请求。桌面版监听固定端口，
// 不做限制的话用户打开的任意网页都能调用本地接口（改设置、触发下载、读取本地文件）。
func withCORS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/") {
			if !localHost(r.Host) {
				writeError(w, http.StatusForbidden, "forbidden")
				return
			}
			if origin := r.Header.Get("Origin"); origin != "" {
				// 只接受 http(s) 的本机 / 局域网页面。沙箱 iframe、file://、data: 页面
				// 以及跨站重定向后浏览器发送的 "Origin: null" 没有主机名，必须拒绝。
				u, err := url.Parse(origin)
				if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || !localHost(u.Host) {
					writeError(w, http.StatusForbidden, "forbidden")
					return
				}
				w.Header().Set("Access-Control-Allow-Origin", origin)
				w.Header().Set("Vary", "Origin")
				w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Range")
				w.Header().Set("Access-Control-Allow-Methods", "GET, POST, DELETE, OPTIONS")
			}
			if r.Method == http.MethodOptions {
				w.WriteHeader(http.StatusNoContent)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// localHost 判断地址是否为本机或局域网：localhost、私有 IP，以及不带点的主机名和 .local 名称。
// 公网域名一律拒绝，也能挡住把域名解析到 127.0.0.1 的 DNS 重绑定攻击。
func localHost(hostport string) bool {
	host := hostport
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	if host == "" {
		// 空主机名不是"不带点的局域网主机名"：Origin: null 等不透明来源解析后就是空。
		return false
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast()
	}
	return !strings.Contains(host, ".") || strings.HasSuffix(host, ".local")
}

// fromLoopback 判断请求是否来自本机（按 TCP 对端地址，不信任任何请求头）。
func fromLoopback(r *http.Request) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	return ip != nil && ip.IsLoopback()
}

// loopbackOrigin 检查浏览器带来的 Origin：没有 Origin（同源 GET、非浏览器客户端）时
// 放行；有 Origin 时必须是本机页面（localhost 或回环 IP）。本机浏览器的请求总是来自
// 127.0.0.1，只看 TCP 对端挡不住用户打开的局域网页面借浏览器调用本机专用接口。
func loopbackOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return false
	}
	host := u.Hostname()
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// localOnly 判断请求是否来自本机上的本机页面：TCP 对端是回环地址，且浏览器
// 带来的 Origin（如有）也是本机。
func localOnly(r *http.Request) bool {
	return fromLoopback(r) && loopbackOrigin(r)
}

// requireJSON 只接受 Content-Type 为 application/json 的请求体。跨站网页能不经
// 预检发出 text/plain、表单等"简单请求"，要求 JSON 后它们必须先通过 CORS 预检。
// 不满足时已写出 415。
func requireJSON(w http.ResponseWriter, r *http.Request) bool {
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		writeError(w, http.StatusUnsupportedMediaType, "请求格式错误：需要 JSON 请求体")
		return false
	}
	return true
}

func queryOr(r *http.Request, key, def string) string {
	if v := strings.TrimSpace(r.URL.Query().Get(key)); v != "" {
		return v
	}
	return def
}

func readJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	return readJSONLimit(w, r, v, 1<<20, "")
}

// readJSONLimit 读取至多 limit 字节的 JSON 请求体。超出上限时，tooLarge 非空则
// 返回 413 和该提示，否则与格式错误一样返回 400。
func readJSONLimit(w http.ResponseWriter, r *http.Request, v any, limit int64, tooLarge string) bool {
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, limit)).Decode(v); err != nil {
		var maxBytes *http.MaxBytesError
		if tooLarge != "" && errors.As(err, &maxBytes) {
			writeError(w, http.StatusRequestEntityTooLarge, tooLarge)
			return false
		}
		writeError(w, http.StatusBadRequest, "请求格式错误")
		return false
	}
	return true
}

func respond(w http.ResponseWriter, v any, err error) {
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, v)
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	if err := json.NewEncoder(w).Encode(v); err != nil {
		log.Printf("write json: %v", err)
	}
}

func writeError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

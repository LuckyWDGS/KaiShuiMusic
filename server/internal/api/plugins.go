package api

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/LuckyWDGS/KaiShuiMusic/server/internal/music"
	"github.com/LuckyWDGS/KaiShuiMusic/server/internal/plugin"
)

// 插件代码按 JSON 字符串提交，换行、引号和反斜杠会被转义，请求体上限留出余量；
// 代码本身的 2 MiB 上限由 plugin.Manager 检查。
const pluginRequestLimit = 4 * plugin.MaxCodeSize

// pluginCodeOrigin 是从本地文件 / 粘贴代码安装时记录的来源（§11.6）。
const pluginCodeOrigin = "file"

func (s *Server) handleListPlugins(w http.ResponseWriter, r *http.Request) {
	s.writePlugins(w)
}

func (s *Server) writePlugins(w http.ResponseWriter) {
	list := []plugin.Status{}
	if s.plugins != nil {
		list = s.plugins.List()
	}
	writeJSON(w, map[string]any{"plugins": list})
}

// pluginManager 检查本机请求与插件功能是否可用；不满足时已写出错误响应。
// 本机请求指 TCP 对端是回环地址，并且浏览器带来的 Origin（如有）也是本机页面。
func (s *Server) pluginManager(w http.ResponseWriter, r *http.Request) (*plugin.Manager, bool) {
	if !localOnly(r) {
		writeError(w, http.StatusForbidden, "只能在运行服务的电脑上管理插件")
		return nil, false
	}
	if s.plugins == nil {
		writeError(w, http.StatusServiceUnavailable, "插件功能不可用")
		return nil, false
	}
	return s.plugins, true
}

func (s *Server) handleInstallPlugin(w http.ResponseWriter, r *http.Request) {
	manager, ok := s.pluginManager(w, r)
	if !ok || !requireJSON(w, r) {
		return
	}
	var body struct {
		Code string `json:"code"`
		URL  string `json:"url"`
	}
	if !readJSONLimit(w, r, &body, pluginRequestLimit, fmt.Sprintf("插件代码超过 %d MiB", plugin.MaxCodeSize>>20)) {
		return
	}
	code, address := body.Code, strings.TrimSpace(body.URL)
	installed := map[string]bool{}
	for _, st := range manager.List() {
		installed[st.ID] = true
	}
	var (
		status plugin.Status
		err    error
	)
	switch {
	case strings.TrimSpace(code) != "" && address != "":
		writeError(w, http.StatusBadRequest, "插件代码和地址只能提供一个")
		return
	case address != "":
		status, err = manager.InstallFromURL(r.Context(), address)
	case strings.TrimSpace(code) != "":
		status, err = manager.Install(r.Context(), code, pluginCodeOrigin)
	default:
		writeError(w, http.StatusBadRequest, "请提供插件代码或插件地址")
		return
	}
	if err != nil {
		// 校验、下载与加载失败都是面向用户的中文说明。
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if !installed[status.ID] {
		// A new ID may be that of a deleted plugin whose state outlived it,
		// e.g. a directory removed by hand.
		s.forgetPluginSource(status.ID)
	}
	writeJSON(w, status)
}

func (s *Server) handleRemovePlugin(w http.ResponseWriter, r *http.Request) {
	manager, ok := s.pluginManager(w, r)
	if !ok {
		return
	}
	id := r.PathValue("id")
	err := manager.Remove(id)
	if !errors.Is(err, plugin.ErrNotFound) {
		// The plugin is gone even when its files could not all be deleted.
		s.forgetPluginSource(id)
	}
	if err != nil {
		writePluginError(w, err)
		return
	}
	s.writePlugins(w)
}

// forgetPluginSource drops the cached audio, addresses, proofs, search results
// and lyrics of a plugin source. Plugin IDs are ASCII slugs, so after a plugin
// is deleted a different platform can be installed under the same ID ("E2E
// 演示" and "E2E 测试" are both plugin-e2e); its songs reuse song IDs of their
// own and must not be served the deleted platform's recordings, which are
// keyed by source and song ID only.
func (s *Server) forgetPluginSource(id string) {
	if !music.IsPluginSource(id) {
		return
	}
	s.diskAudio.purgeSource(id)
	s.audio.invalidateSource(id)
	s.music.ForgetSource(id)
}

func (s *Server) handleSetPluginEnabled(w http.ResponseWriter, r *http.Request) {
	manager, ok := s.pluginManager(w, r)
	if !ok || !requireJSON(w, r) {
		return
	}
	var body struct {
		Enabled *bool `json:"enabled"`
	}
	if !readJSON(w, r, &body) {
		return
	}
	if body.Enabled == nil {
		writeError(w, http.StatusBadRequest, "缺少 enabled 参数")
		return
	}
	status, err := manager.SetEnabled(r.PathValue("id"), *body.Enabled)
	if err != nil {
		writePluginError(w, err)
		return
	}
	writeJSON(w, status)
}

func writePluginError(w http.ResponseWriter, err error) {
	if errors.Is(err, plugin.ErrNotFound) {
		writeError(w, http.StatusNotFound, err.Error())
		return
	}
	writeError(w, http.StatusInternalServerError, err.Error())
}

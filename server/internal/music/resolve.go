package music

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/LuckyWDGS/KaiShuiMusic/server/internal/audioprobe"
	"github.com/LuckyWDGS/KaiShuiMusic/server/internal/match"
	"github.com/LuckyWDGS/KaiShuiMusic/server/internal/provider"
	"github.com/guohuiyuan/go-music-dl/core"
	"github.com/guohuiyuan/music-lib/model"
	"github.com/guohuiyuan/music-lib/soda"
)

// 搜索与验证按平台并行，取第一个身份匹配且可播放的完整音源。
var switchSources = []string{"netease", "qq", "kugou", "kuwo", "migu", "qianqian"}

const (
	resolveTimeout = 12 * time.Second
	sourceTimeout  = 5 * time.Second
	searchDeadline = 3 * time.Second
	resolveTTL     = 3 * time.Minute
	previewTTL     = 20 * time.Second
	fallbackDelay  = 600 * time.Millisecond
)

var (
	errNoCompleteAudio = errors.New("暂未找到可播放的完整音源，请稍后重试")
	errNoPlaybackURL   = errors.New("未返回播放地址")
)

// 未完成的上游请求不能证明歌曲不存在；保留原因供缓存和 API 区分可重试失败。
type playbackTransientError struct{ cause error }

func (e *playbackTransientError) Error() string { return "音源暂时不可用，请稍后重试" }
func (e *playbackTransientError) Unwrap() error { return e.cause }

// IsPlaybackTransient identifies transport, cancellation and explicitly uncertain
// source failures. A confirmed preview or empty successful search is not transient.
func IsPlaybackTransient(err error) bool {
	var temporary *playbackTransientError
	var network net.Error
	return errors.As(err, &temporary) || errors.As(err, &network) ||
		errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, errGDStudioRateLimit)
}

func playbackFailure(err error) error {
	if err == nil || errors.Is(err, errNoPlaybackURL) || IsPlaybackTransient(err) {
		return err
	}
	return &playbackTransientError{cause: err}
}

type Resolved struct {
	Song      model.Song `json:"song"`
	Preview   bool       `json:"preview"`
	Switched  bool       `json:"switched"`
	ExpiresAt int64      `json:"expires_at"` // 毫秒；前端不能永久缓存试听或签名地址
}

type resolutionOutcome struct {
	resolved *Resolved
	err      error
}

// 补充接口提供目录与播放地址，歌曲仍保留原平台身份，并共用完整性验证。
type playbackProvider interface {
	search(context.Context, string, string) ([]model.Song, error)
	playURL(context.Context, model.Song) (model.Song, string, error)
}

type playbackResolver struct {
	cache        *ttlCache
	slots        chan struct{}
	bySource     sync.Map // 每个平台至多占两个 SDK 调用，故障平台不能耗尽公共槽位
	search       func(string) core.SearchFunc
	download     func(string) func(*model.Song) (string, error)
	soda         func(*model.Song) (*soda.DownloadInfo, error)
	client       *http.Client
	budget       time.Duration
	hedge        time.Duration
	supplemental playbackProvider
	catalog      func(context.Context, string) ([]model.Song, error)
	catalogHedge time.Duration
	hints        *playbackHints
	// 插件来源：注册表（nil 表示不启用插件）、SSRF 安全的探测/代理客户端，
	// 以及插件随地址返回的请求头。
	providers     atomic.Pointer[provider.Registry]
	pluginNet     *pluginNet
	streamHeaders *streamHeaderStore
}

func newPlaybackResolver() *playbackResolver {
	return &playbackResolver{
		cache: newTTLCache(512), slots: make(chan struct{}, 12),
		search: core.GetSearchFunc, download: core.GetDownloadFunc,
		soda: func(song *model.Song) (*soda.DownloadInfo, error) {
			return core.NewSodaClient(core.CM.Get("soda")).GetDownloadInfo(song)
		},
		client: &http.Client{Timeout: 2 * time.Second, Transport: PlaybackTransport}, budget: resolveTimeout, hedge: fallbackDelay,
		supplemental:  newGDStudio(),
		catalog:       newNeteaseCatalog().search,
		catalogHedge:  fallbackDelay,
		hints:         newPlaybackHints(""),
		pluginNet:     newPluginNet(),
		streamHeaders: newStreamHeaderStore(),
	}
}

func trackKey(song model.Song) string { return song.Source + ":" + song.ID }

// 补充接口标记只对内置来源有意义；插件歌曲的 Extra 来自客户端，不能借它改变
// 缓存键或取流路径。
func viaGDStudio(song model.Song) bool {
	return song.Extra["playback_provider"] == "gdstudio" && !IsPluginSource(song.Source)
}

func playbackCandidateKey(song model.Song) string {
	key := trackKey(song)
	if viaGDStudio(song) {
		key += ":via:gdstudio"
		// 目录 ID 与接口取流 ID 不一定相同，失败缓存和全曲证明不能串线。
		if urlID := song.Extra["gdstudio_url_id"]; urlID != "" && urlID != song.ID {
			key += ":url-id:" + url.QueryEscape(urlID)
		}
	}
	return key
}

func playbackURLKey(song model.Song) string { return "url:" + playbackCandidateKey(song) }

// 同一首取流请求可能使用不同的目录 ID；本轮去重按接口实际收到的 ID 判断。
// 地址缓存和全曲证明仍保留目录身份，不能跨歌曲继承验证结果。
func playbackRequestKey(song model.Song) string {
	if viaGDStudio(song) {
		id := song.Extra["gdstudio_url_id"]
		if id == "" {
			id = song.ID
		}
		return "request:" + song.Source + ":via:gdstudio:" + url.QueryEscape(id)
	}
	return "request:" + playbackCandidateKey(song)
}

// 上游会修改 Song 的音质字段和 Extra；每次调用均使用独立副本。
func copySong(song model.Song) model.Song {
	if song.Extra != nil {
		extra := make(map[string]string, len(song.Extra))
		for k, v := range song.Extra {
			extra[k] = v
		}
		song.Extra = extra
	}
	return song
}

// 上游 SDK 暂不接受 context。超时后不再等待，但直到真实调用结束才释放槽位，
// 防止快速切歌和预取把仍在运行的 SDK 请求无限堆积。
func upstreamCall[T any](ctx context.Context, p *playbackResolver, source string, timeout time.Duration, fn func() (T, error)) (T, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var zero T
	value, _ := p.bySource.LoadOrStore(source, make(chan struct{}, 2))
	local := value.(chan struct{})
	select {
	case <-ctx.Done():
		return zero, ctx.Err()
	case local <- struct{}{}:
	}
	select {
	case <-ctx.Done():
		<-local
		return zero, ctx.Err()
	case p.slots <- struct{}{}:
	}
	type result struct {
		value T
		err   error
	}
	ch := make(chan result, 1)
	go func() {
		defer func() { <-p.slots; <-local }()
		res := result{}
		defer func() {
			if recovered := recover(); recovered != nil {
				res.err = fmt.Errorf("音源请求失败: %v", recovered)
			}
			ch <- res
		}()
		res.value, res.err = fn()
	}()
	select {
	case <-ctx.Done():
		return zero, ctx.Err()
	case res := <-ch:
		return res.value, res.err
	}
}

func (s *Service) Resolve(song model.Song) (*Resolved, error) {
	return s.ResolveContext(context.Background(), song, nil)
}

// failed 为浏览器刚刚播放失败的歌曲：刷新地址，并与其它候选并行恢复当前歌曲。
func (s *Service) ResolveContext(ctx context.Context, song model.Song, failed *model.Song) (*Resolved, error) {
	if song.ID == "" || song.Source == "" {
		return nil, errors.New("缺少歌曲信息")
	}
	p := s.playback
	key := "resolve:" + playbackCandidateKey(song)
	failedKey := ""
	if failed != nil && failed.ID != "" && failed.Source != "" {
		failedKey = trackKey(*failed)
		p.cache.Delete(key)
		for _, urlKey := range []string{"url:" + failedKey, "url:" + failedKey + ":via:gdstudio", playbackURLKey(*failed)} {
			if value, ok := p.cache.Get(urlKey); ok {
				if previous, ok := value.(urlResult); ok {
					p.cache.Delete("probe:" + failed.Source + ":" + previous.url)
				}
			}
			p.cache.Delete(urlKey)
		}
		p.cache.Delete("soda:" + failed.ID)
		s.RevokePlaybackProof(*failed)
		key += ":without:" + playbackCandidateKey(*failed)
		p.cache.Delete(key)
	}
	result, err := cachedPlaybackContext(ctx, p.cache, key, func(result resolutionOutcome) time.Duration {
		if result.err != nil {
			return previewTTL
		}
		return resolveTTL
	}, func(parent context.Context) (resolutionOutcome, error) {
		work, cancel := context.WithTimeout(parent, p.budget)
		defer cancel()
		res, err := p.resolve(work, song, failed)
		if IsPlaybackTransient(err) {
			return resolutionOutcome{}, err
		}
		return resolutionOutcome{res, err}, nil
	})
	if err != nil {
		return nil, err
	}
	res, err := result.resolved, result.err
	if err == nil && failedKey != "" {
		ttl := time.Until(time.UnixMilli(res.ExpiresAt))
		if ttl > 0 {
			p.cache.Set("resolve:"+playbackCandidateKey(song), resolutionOutcome{resolved: res}, ttl)
		}
	}
	return res, err
}

func (p *playbackResolver) cachedResolved(song model.Song) (*Resolved, bool) {
	value, ok := p.cache.Get("resolve:" + playbackCandidateKey(song))
	outcome, valid := value.(resolutionOutcome)
	return outcome.resolved, ok && valid && outcome.err == nil && outcome.resolved != nil
}

type playableResult struct {
	song     model.Song
	preview  bool
	playable bool
	err      error
}

type playbackSearchResult struct {
	song *model.Song
	err  error
}

func resolvedResult(result playableResult, switched bool) *Resolved {
	ttl := resolveTTL
	if result.preview {
		ttl = previewTTL
	}
	return &Resolved{Song: result.song, Preview: result.preview, Switched: switched, ExpiresAt: time.Now().Add(ttl).UnixMilli()}
}

func (p *playbackResolver) resolve(ctx context.Context, song model.Song, failed *model.Song) (*Resolved, error) {
	type directCandidate struct {
		song      model.Song
		preferred bool
	}
	failedKey := ""
	if failed != nil && failed.ID != "" && failed.Source != "" {
		failedKey = playbackCandidateKey(*failed)
	}
	// 已播放失败的地址不能经 Song.URL 或 SDK 的 URL 优先逻辑再次复用。
	if failedKey == playbackCandidateKey(song) {
		song.URL = ""
	}
	direct := []directCandidate{{song: song}}
	addDirect := func(candidate directCandidate) {
		key := playbackCandidateKey(candidate.song)
		for i := range direct {
			if playbackCandidateKey(direct[i].song) == key {
				// 同 ID 的补充候选可能也是历史 hint，合并后只计一次优先等待。
				direct[i].preferred = direct[i].preferred || candidate.preferred
				return
			}
		}
		direct = append(direct, candidate)
	}
	// 已有网易歌曲ID可直接请求补充接口，不再先按歌名重新搜索同一首。
	if song.Source == "netease" && song.Extra["playback_provider"] != "gdstudio" && song.Duration > 0 && p.supplemental != nil {
		candidate := copySong(song)
		candidate.URL = ""
		if candidate.Extra == nil {
			candidate.Extra = make(map[string]string)
		}
		candidate.Extra["playback_provider"] = "gdstudio"
		if playbackCandidateKey(candidate) != failedKey {
			addDirect(directCandidate{song: candidate, preferred: true})
		}
	}
	if failedKey != "" && failedKey != playbackCandidateKey(song) && len(searchCandidates([]model.Song{*failed}, failed.Source, song)) == 1 {
		candidate := copySong(*failed)
		candidate.URL = ""
		addDirect(directCandidate{song: candidate})
	}
	if hint, ok := p.hints.lookup(song); ok && playbackCandidateKey(hint) != failedKey && playbackCandidateKey(hint) != playbackCandidateKey(song) {
		addDirect(directCandidate{song: hint, preferred: true})
	}
	type directResult struct {
		playableResult
		preferred bool
	}
	original := make(chan directResult, len(direct))
	alternative := make(chan playbackSearchResult, 1)
	excluded := make(map[string]bool, len(direct)+1)
	if failedKey != "" {
		excluded[failedKey] = true
		excluded[playbackRequestKey(*failed)] = true
	}
	preferredRemaining := 0
	for _, candidate := range direct {
		// 直接候选已由同一轮验证，搜索不能因临时失败不再负缓存而重复取它。
		excluded[playbackCandidateKey(candidate.song)] = true
		excluded[playbackRequestKey(candidate.song)] = true
		if candidate.preferred {
			preferredRemaining++
		}
		go func() { original <- directResult{p.checkPlayable(ctx, candidate.song), candidate.preferred} }()
	}
	delay := p.hedge
	if (song.IsVIP || failedKey != "") && preferredRemaining == 0 {
		delay = 0
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	started, alternateDone := false, false
	originalRemaining := len(direct)
	var failures []error
	finish := func(result playableResult) (*Resolved, error) {
		switched := trackKey(result.song) != trackKey(song)
		p.hints.remember(song, result.song)
		return resolvedResult(result, switched), nil
	}
	startFallback := func() {
		if started {
			return
		}
		started = true
		go func() {
			song, err := p.findSwitchSong(ctx, song, excluded)
			alternative <- playbackSearchResult{song, err}
		}()
	}
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case result := <-original:
			originalRemaining--
			if result.playable && !result.preview {
				return finish(result.playableResult)
			}
			failures = append(failures, result.err)
			if result.preferred {
				// 结束本轮优先等待；一次失败不删除曾验证过的静态 ID 提示。
				preferredRemaining--
			}
			if preferredRemaining == 0 || originalRemaining == 0 {
				startFallback()
			}
		case <-timer.C:
			startFallback()
		case alt := <-alternative:
			alternateDone = true
			if alt.song != nil {
				return finish(playableResult{song: *alt.song})
			}
			failures = append(failures, alt.err)
		}
		if originalRemaining == 0 && alternateDone {
			if err := errors.Join(failures...); err != nil {
				return nil, playbackFailure(err)
			}
			return nil, errNoCompleteAudio
		}
	}
}

type urlResult struct {
	song model.Song
	url  string
	err  error
}

func (p *playbackResolver) playURL(ctx context.Context, song model.Song) (model.Song, string, error) {
	res, err := cachedPlaybackContext(ctx, p.cache, playbackURLKey(song), func(res urlResult) time.Duration {
		if IsPlaybackTransient(res.err) {
			return 0
		}
		if res.err != nil {
			return 5 * time.Second
		}
		return resolveTTL
	}, func(work context.Context) (urlResult, error) {
		candidate := copySong(song)
		if IsPluginSource(candidate.Source) {
			candidate.URL = ""
			return p.pluginPlayURL(work, candidate), nil
		}
		if validPlaybackURL(candidate.URL) && !isPreviewURL(candidate, candidate.URL) {
			// 搜索/上一轮解析已带的地址先复用。过期签名或试听不能阻止本次
			// SDK 刷新同一首歌；验证结果稍后由 checkPlayable 直接命中缓存。
			probe, err := p.probe(work, candidate.Source, candidate.URL)
			if err == nil && fullDurationMatches(candidate.Duration, probe.duration, false) {
				return urlResult{song: candidate, url: candidate.URL}, nil
			}
		}
		candidate.URL = ""
		if candidate.Extra["playback_provider"] == "gdstudio" {
			if p.supplemental == nil {
				return urlResult{err: errors.New("补充音源暂不可用")}, nil
			}
			work, cancel := context.WithTimeout(work, gdStudioTimeout)
			defer cancel()
			resolved, address, err := p.supplemental.playURL(work, candidate)
			if err == nil && !validPlaybackURL(address) {
				err = errNoPlaybackURL
			}
			resolved.URL = address
			return urlResult{song: resolved, url: address, err: playbackFailure(err)}, nil
		}
		fn := p.download(song.Source)
		if fn == nil {
			return urlResult{err: errNoPlaybackURL}, nil
		}
		// 有其它平台并行兜底，不在同一个失败接口上串行重试两轮。
		u, err := upstreamCall(work, p, song.Source, sourceTimeout, func() (urlResult, error) {
			address, err := fn(&candidate)
			return urlResult{song: candidate, url: address, err: err}, nil
		})
		if err != nil {
			return urlResult{err: playbackFailure(err)}, nil
		}
		if u.err == nil && !validPlaybackURL(u.url) {
			u.err = errNoPlaybackURL
		}
		u.err = playbackFailure(u.err)
		u.song.URL = u.url
		return u, nil
	})
	if err != nil {
		return song, "", err
	}
	return res.song, res.url, res.err
}

func validPlaybackURL(address string) bool {
	u, err := url.Parse(address)
	return err == nil && u.Host != "" && (u.Scheme == "http" || u.Scheme == "https")
}

func (s *Service) PlayURL(song *model.Song) (string, error) {
	return s.PlayURLContext(context.Background(), song)
}

func (s *Service) PlayURLContext(ctx context.Context, song *model.Song) (string, error) {
	_, address, err := s.playback.playURL(ctx, *song)
	return address, err
}

func (s *Service) SodaInfo(song *model.Song) (*soda.DownloadInfo, error) {
	return s.SodaInfoContext(context.Background(), song)
}

func (s *Service) SodaInfoContext(ctx context.Context, song *model.Song) (*soda.DownloadInfo, error) {
	return s.playback.sodaInfo(ctx, *song)
}

func (p *playbackResolver) sodaInfo(ctx context.Context, song model.Song) (*soda.DownloadInfo, error) {
	return cachedPlaybackContext(ctx, p.cache, "soda:"+song.ID, func(info *soda.DownloadInfo) time.Duration {
		if info.Preview {
			return previewTTL
		}
		return resolveTTL
	}, func(work context.Context) (*soda.DownloadInfo, error) {
		candidate := copySong(song)
		info, err := upstreamCall(work, p, "soda", sourceTimeout, func() (*soda.DownloadInfo, error) {
			return p.soda(&candidate)
		})
		if err == nil && (info == nil || info.URL == "") {
			err = errNoPlaybackURL
		}
		return info, playbackFailure(err)
	})
}

func (p *playbackResolver) checkPlayable(ctx context.Context, song model.Song) playableResult {
	unavailable := func(err error) playableResult {
		if errors.Is(err, errNoPlaybackURL) {
			return playableResult{}
		}
		return playableResult{err: playbackFailure(err)}
	}
	if ctx.Err() != nil {
		return unavailable(ctx.Err())
	}
	ticket := p.beginProofWrite(song)
	defer ticket.release()
	if song.Source == "soda" {
		info, err := p.sodaInfo(ctx, song)
		if err != nil {
			return unavailable(err)
		}
		if info.Preview || isPreviewURL(song, info.URL) || !fullDurationMatches(song.Duration, info.Duration, true) {
			return playableResult{song: song, preview: true}
		}
		if song.Duration <= 0 {
			song.Duration = int(math.Round(info.Duration))
		}
		if !ticket.bind(ctx, song, info.URL) {
			return unavailable(context.Canceled)
		}
		// 官方播放器响应包含完整性标记与真实流时长。明文流同时验证 CDN；
		// 加密流在解密前无法读取容器，只接受官方明确返回的整曲信息。
		if strings.TrimSpace(info.PlayAuth) == "" {
			probe, err := p.probe(ctx, song.Source, info.URL)
			if err != nil {
				return unavailable(err)
			}
			if !fullDurationMatches(song.Duration, probe.duration, true) {
				return playableResult{}
			}
		}
		song.URL = info.URL
		if !p.recordFull(ctx, ticket, song, info.URL, "soda:"+song.ID, "probe:"+song.Source+":"+info.URL) {
			return unavailable(context.Canceled)
		}
		return playableResult{song: song, playable: true}
	}
	candidate, address, err := p.playURL(ctx, song)
	if err != nil {
		return unavailable(err)
	}
	// SDK 取流可能把元数据改成试听时长，不能用它覆盖调用前的整曲期望。
	// 插件来源的取流结果不带时长，缓存里的时长是上一个调用方的期望（如换源时
	// 借用的原曲时长）；目录时长未知（0）时也以本次调用为准，按未知时长规则验证。
	if song.Duration > 0 || IsPluginSource(song.Source) {
		candidate.Duration = song.Duration
	}
	if isPreviewURL(candidate, address) {
		return playableResult{song: candidate, preview: true}
	}
	if !ticket.bind(ctx, candidate, address) {
		return unavailable(context.Canceled)
	}
	probe, err := p.probe(ctx, candidate.Source, address)
	if err != nil {
		return unavailable(err)
	}
	if !acceptFullDuration(candidate, probe.duration) {
		return playableResult{}
	}
	if candidate.Duration <= 0 {
		// 目录未给时长（仅插件来源会走到这里）：以实测整曲时长作为之后播放
		// 验证和缓存提交的期望值。
		candidate.Duration = roundedDuration(probe.duration)
	}
	if !p.recordFull(ctx, ticket, candidate, address, playbackURLKey(candidate), "probe:"+candidate.Source+":"+address) {
		return unavailable(context.Canceled)
	}
	return playableResult{song: candidate, playable: true}
}

type fullProof struct {
	address string
	song    model.Song
}

// VerifyPlaybackContext binds streaming to the exact provider, address and
// duration that passed validation. Expired URLs must be verified again before
// any bytes are sent; old clients may omit duration only while a proof exists.
func (s *Service) VerifyPlaybackContext(ctx context.Context, song model.Song) (model.Song, error) {
	if err := ctx.Err(); err != nil {
		return model.Song{}, err
	}
	if song.ID == "" || song.Source == "" {
		return model.Song{}, errors.New("缺少歌曲信息")
	}
	if value, ok := s.playback.cache.Get("full:" + playbackCandidateKey(song)); ok {
		if proof, valid := value.(fullProof); valid && (song.URL == "" || song.URL == proof.address) {
			if song.Duration > 0 && !fullDurationMatches(song.Duration, float64(proof.song.Duration), false) {
				return model.Song{}, errors.New("音源时长与完整歌曲不一致")
			}
			return copySong(proof.song), nil
		}
	}
	if song.Duration <= 0 {
		return model.Song{}, errors.New("播放验证已过期，请重新解析歌曲")
	}
	result := s.playback.checkPlayable(ctx, song)
	if result.err != nil {
		return model.Song{}, result.err
	}
	if !result.playable || result.preview {
		return model.Song{}, errors.New("暂未找到可播放的完整音源")
	}
	return result.song, nil
}

// CompleteAudio checks decrypted bytes against the trusted expected duration.
func CompleteAudio(song model.Song, data []byte) bool {
	return fullDurationMatches(song.Duration, audioprobe.Duration(data, int64(len(data)), 0), false)
}

// 只读取服务端建立的证明，不信任调用者传入的 Extra 标记。
func (s *Service) IsVerifiedFull(song model.Song) bool {
	value, ok := s.playback.cache.Get("full:" + playbackCandidateKey(song))
	proof, valid := value.(fullProof)
	return ok && valid && (song.URL == "" || song.URL == proof.address) &&
		(song.Duration <= 0 || fullDurationMatches(song.Duration, float64(proof.song.Duration), false))
}

func (p *playbackResolver) recordFull(ctx context.Context, ticket *proofWrite, song model.Song, address string, keys ...string) bool {
	p.cache.mu.Lock()
	defer p.cache.mu.Unlock()
	if ticket == nil || ticket.cache != p.cache || ctx.Err() != nil || ticket.revoked.Load() ||
		ticket.key != "full:"+playbackCandidateKey(song) || ticket.address != address {
		return false
	}
	if _, active := p.cache.proofWrites[ticket.key][ticket]; !active {
		return false
	}
	now := time.Now()
	expires := now.Add(resolveTTL)
	for _, key := range keys {
		if item, ok := p.cache.items[key]; ok && item.expires.Before(expires) {
			expires = item.expires
		}
	}
	if expires.After(now) {
		song.URL = address
		p.cache.setLocked("full:"+playbackCandidateKey(song), fullProof{address: address, song: copySong(song)}, expires.Sub(now))
		return true
	}
	return false
}

func fullDurationMatches(expected int, actual float64, authoritative bool) bool {
	return match.DurationMatches(expected, actual, authoritative)
}

type audioProbe struct{ duration float64 }

// 读取真实容器的时长，避免把歌曲元数据的全曲时长当成试听流的时长。
// 常规格式只需首段；moov 在末尾或 Ogg 才追加一次尾部请求。
func (p *playbackResolver) probe(ctx context.Context, source, address string) (audioProbe, error) {
	return cachedPlaybackContext(ctx, p.cache, "probe:"+source+":"+address, func(probe audioProbe) time.Duration {
		if probe.duration <= 0 {
			return 0
		}
		return resolveTTL
	}, func(parent context.Context) (audioProbe, error) {
		work, cancel := context.WithTimeout(parent, 2*time.Second)
		defer cancel()
		data, total, ct, err := p.probeRange(work, source, address, "bytes=0-16383", 16384)
		if err != nil {
			return audioProbe{}, err
		}
		if core.DetectAudioExtBySignature(data) == "" {
			prefix := strings.TrimSpace(string(data[:min(len(data), 128)]))
			if strings.HasPrefix(prefix, "<") || strings.HasPrefix(prefix, "{") || strings.HasPrefix(prefix, "[") || !strings.HasPrefix(ct, "audio/") {
				return audioProbe{}, errors.New("音源返回的不是可播放音频")
			}
		}
		duration := audioprobe.Duration(data, total, 0)
		if duration == 0 && len(data) >= 10 && string(data[:3]) == "ID3" {
			offset := audioprobe.ID3Size(data)
			if offset >= int64(len(data)) && offset < total && offset < 4<<20 {
				chunk, _, _, err := p.probeRange(work, source, address, fmt.Sprintf("bytes=%d-%d", offset, offset+16383), 16384)
				if err == nil {
					duration = audioprobe.MP3Duration(chunk, total, offset)
				}
			}
		}
		isMP4 := len(data) >= 8 && string(data[4:8]) == "ftyp"
		isOgg := bytes.HasPrefix(data, []byte("OggS"))
		if duration == 0 && (isMP4 || isOgg) {
			tail, _, _, err := p.probeRange(work, source, address, "bytes=-65536", 65536)
			if err == nil {
				if isMP4 {
					duration = audioprobe.MP4Duration(tail)
				} else {
					duration = audioprobe.OggDuration(data, tail)
				}
			}
		}
		return audioProbe{duration}, nil
	})
}

func (p *playbackResolver) probeRange(ctx context.Context, source, address, byteRange string, limit int64) ([]byte, int64, string, error) {
	req, err := p.newSourceRequest(http.MethodGet, address, source, byteRange)
	if err != nil {
		return nil, 0, "", err
	}
	req.Header.Set("Accept-Encoding", "identity")
	resp, err := p.sourceClient(source, false).Do(req.WithContext(ctx))
	if err != nil {
		return nil, 0, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		return nil, 0, "", errors.New("音频地址不可用")
	}
	total := resp.ContentLength
	if resp.StatusCode == http.StatusPartialContent {
		total = 0
		if _, raw, ok := strings.Cut(resp.Header.Get("Content-Range"), "/"); ok {
			total, _ = strconv.ParseInt(raw, 10, 64)
		}
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit))
	if err != nil || len(data) == 0 {
		return nil, 0, "", errors.New("音频内容为空或读取失败")
	}
	return data, total, strings.ToLower(resp.Header.Get("Content-Type")), nil
}

func isPreviewURL(song model.Song, address string) bool {
	if song.Source == "apple" {
		return true
	}
	for key, value := range song.Extra {
		switch strings.ToLower(key) {
		case "is_preview", "preview", "is_trial", "trial", "free_trial":
			if value == "1" || strings.EqualFold(value, "true") {
				return true
			}
		case "freetrialinfo", "free_trial_info":
			var trial struct{ Start, End float64 }
			if json.Unmarshal([]byte(value), &trial) == nil && trial.End > trial.Start {
				return true
			}
		}
	}
	u, err := url.Parse(strings.ToLower(address))
	if err != nil {
		return false
	}
	for _, marker := range []string{"/preview/", "/trial/", "/freetrial/", "/audiopreview"} {
		if strings.Contains(u.Path, marker) {
			return true
		}
	}
	for _, key := range []string{"preview", "is_preview", "trial", "free_trial"} {
		if value := u.Query().Get(key); value == "1" || value == "true" {
			return true
		}
	}
	return false
}

type switchCandidate struct {
	song    model.Song
	score   float64
	durDiff int
}

func (p *playbackResolver) findSwitchSong(ctx context.Context, orig model.Song, excluded map[string]bool) (*model.Song, error) {
	if strings.TrimSpace(orig.Name) == "" {
		return nil, nil
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	// 已启用且同时能搜索和取流的插件也作为跨平台候选。
	plugins := pluginIDs(p.registry().SearchStreamers())
	results := make(chan playbackSearchResult, len(switchSources)+len(plugins)+1)
	count := 0
	for _, src := range switchSources {
		if src == orig.Source || p.search(src) == nil {
			continue
		}
		count++
		go func() {
			song, err := p.matchSource(ctx, src, orig, excluded)
			results <- playbackSearchResult{song, err}
		}()
	}
	for _, src := range plugins {
		if src == orig.Source {
			continue
		}
		count++
		go func() {
			song, err := p.matchPlugin(ctx, src, orig, excluded)
			results <- playbackSearchResult{song, err}
		}()
	}
	// 独立解析服务可补回 SDK 匿名搜索提前过滤的记录。没有原曲歌手或期望
	// 时长时不自动采用这类候选；其搜索结果本身不能证明原唱与全曲。
	if p.supplemental != nil && orig.Duration > 0 && strings.TrimSpace(orig.Artist) != "" {
		count++
		go func() {
			song, err := p.matchSupplemental(ctx, orig, excluded)
			results <- playbackSearchResult{song, err}
		}()
	}
	var failures []error
	for range count {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case result := <-results:
			if result.song != nil {
				return withCover(*result.song, orig), nil
			}
			failures = append(failures, result.err)
		}
	}
	return nil, errors.Join(failures...)
}

func (p *playbackResolver) matchSource(ctx context.Context, src string, orig model.Song, excluded map[string]bool) (*model.Song, error) {
	return p.matchSearch(ctx, src, orig, excluded, nil, "match-search:"+src+":", func(work context.Context, query string) ([]model.Song, error) {
		return upstreamCall(work, p, src, searchDeadline, func() ([]model.Song, error) { return p.search(src)(query) })
	})
}

func (p *playbackResolver) matchPlugin(ctx context.Context, src string, orig model.Song, excluded map[string]bool) (*model.Song, error) {
	return p.matchSearch(ctx, src, orig, excluded, nil, "match-search:"+src+":", func(work context.Context, query string) ([]model.Song, error) {
		searcher, ok := p.registry().Searcher(src)
		if !ok {
			return nil, nil
		}
		work, cancel := context.WithTimeout(work, searchDeadline)
		defer cancel()
		return upstreamCall(work, p, src, searchDeadline, func() ([]model.Song, error) {
			res, err := searcher.Search(work, query, 1, provider.SearchMusic)
			if err != nil {
				logPluginError(src, "换源搜索", err)
				return nil, err
			}
			return songsFromTracks(src, res.Tracks), nil
		})
	})
}

func (p *playbackResolver) matchSearch(ctx context.Context, src string, orig model.Song, excluded map[string]bool, claim func(string) bool, cachePrefix string, search func(context.Context, string) ([]model.Song, error)) (*model.Song, error) {
	name, artist := strings.TrimSpace(orig.Name), strings.TrimSpace(orig.Artist)
	queries := []string{strings.TrimSpace(name + " " + artist)}
	if artist != "" {
		queries = append(queries, name)
	}
	seen := make(map[string]bool)
	var failures []error
	for _, query := range queries {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		found, err := cachedPlaybackContext(ctx, p.cache, cachePrefix+query, func(songs []model.Song) time.Duration {
			if len(songs) == 0 {
				return previewTTL
			}
			return 5 * time.Minute
		}, func(work context.Context) ([]model.Song, error) {
			return search(work, query)
		})
		if err != nil {
			failures = append(failures, playbackFailure(err))
			continue
		}
		candidates := searchCandidates(found, src, orig)
		var batch []switchCandidate
		for _, candidate := range candidates {
			key := playbackCandidateKey(candidate.song)
			requestKey := playbackRequestKey(candidate.song)
			if !excluded[key] && !excluded[requestKey] && !seen[key] {
				seen[key] = true
				// 两个目录可能返回相同 ID，同轮只让其中一条路径取流与验证。
				if claim != nil && !claim(requestKey) {
					continue
				}
				if candidate.song.Duration <= 0 && (viaGDStudio(candidate.song) || IsPluginSource(candidate.song.Source)) {
					// 目录未给时长时，以原曲为期望值；随后必须读取真实音频
					// 容器并核对，不能把补填的元数据当完整性证明。
					candidate.song.Duration = orig.Duration
				}
				batch = append(batch, candidate)
			}
			if len(batch) == 3 {
				break
			}
		}
		song, err := p.firstPlayable(ctx, batch)
		if song != nil {
			return song, nil
		}
		failures = append(failures, err)
		// 有搜索结果但版本不匹配或全部不可播，也尝试只搜歌名。
	}
	return nil, errors.Join(failures...)
}

func (p *playbackResolver) firstPlayable(ctx context.Context, candidates []switchCandidate) (*model.Song, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	results := make(chan playableResult, len(candidates))
	workers := len(candidates)
	if workers > 0 && candidates[0].song.Extra["playback_provider"] == "gdstudio" {
		// 补充服务最多两个并发，第三个候选留在本地等待，不能因我们自己
		// 的扇出触发 busy 后被误记为不可播放。
		workers = min(workers, 2)
	}
	// 空闲 worker 共用候选队列，不能把第三项固定排在一个慢请求后面。
	jobs := make(chan switchCandidate, len(candidates))
	for _, candidate := range candidates {
		jobs <- candidate
	}
	close(jobs)
	for range workers {
		go func() {
			for candidate := range jobs {
				if ctx.Err() != nil {
					return
				}
				results <- p.checkPlayable(ctx, candidate.song)
			}
		}()
	}
	var failures []error
	for range candidates {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case result := <-results:
			if result.playable && !result.preview {
				return &result.song, nil
			}
			failures = append(failures, result.err)
		}
	}
	return nil, errors.Join(failures...)
}

// searchCandidates keeps the first 20 results that match.Compare accepts as
// the same recording, best title score first, then closest duration.
func searchCandidates(songs []model.Song, src string, orig model.Song) []switchCandidate {
	var out []switchCandidate
	want := matchTrack(orig)
	for _, candidate := range songs[:min(len(songs), 20)] {
		if candidate.ID == "" {
			continue
		}
		result, ok := match.Compare(want, matchTrack(candidate))
		if !ok {
			continue
		}
		candidate.Source = src
		out = append(out, switchCandidate{song: candidate, score: result.Score, durDiff: result.DurationDiff})
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].score != out[j].score {
			return out[i].score > out[j].score
		}
		return out[i].durDiff < out[j].durDiff
	})
	return out
}

func matchTrack(song model.Song) match.Track {
	return match.Track{Title: song.Name, Artist: song.Artist, Duration: song.Duration}
}

func withCover(song, orig model.Song) *model.Song {
	if song.Cover == "" {
		song.Cover = orig.Cover
	}
	return &song
}

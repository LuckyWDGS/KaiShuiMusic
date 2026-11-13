// 播放器核心：播放队列、播放模式、歌词、自动换源。PC / 手机 / 电视三端共用。
import { defineStore } from 'pinia'
import { computed, onScopeDispose, ref, shallowRef, watch } from 'vue'
import { api, getServerBase, LOCAL_FILE, streamUrl } from '@/api'
import type { Resolved, Song, Station } from '@/types'
import { coverUrl, songKey } from '@/utils/format'
import { currentLineIndex, parseLyric, type LyricLine } from '@/utils/lyric'
import { SongResolutionCache } from '@/utils/resolveCache'
import { useLibrary } from './library'
import { toast } from './toast'

export type PlayMode = 'list' | 'single' | 'shuffle'
/** feed：为你推荐歌曲流（播完自动加载更多）；list：普通歌单 / 搜索结果 */
export type QueueContext = 'feed' | 'list'

type Navigation = {
  direction: 1 | -1
  attempted: Set<string>
  historyTarget: number
}

const STORE_KEY = 'kaishui.player'

export const usePlayer = defineStore('player', () => {
  // 两个音频元素轮换：audio 正在播放，standby 在后台提前缓冲下一首（或推荐页待播的歌），
  // 切歌时直接换成 standby，省去重新连接音源、缓冲开头的几秒等待。
  const audios = [new Audio(), new Audio()]
  for (const a of audios) a.preload = 'auto'
  let audio = audios[0]
  let standby = audios[1]
  let standbyUrl = ''
  let standbyKey = ''
  let standbySong: Song | null = null
  let standbyResolved: Resolved | null = null

  const queue = ref<Song[]>([])
  const index = ref(-1)
  const context = ref<QueueContext>('list')
  /** 播放列表的来源名称，显示在播放列表面板标题下方（如"我喜欢的音乐"） */
  const queueSource = ref('')
  /** 正在收听的听歌模式频道；为空表示默认的推荐流 */
  const station = ref<Station | null>(null)
  const mode = ref<PlayMode>('list')
  const playing = ref(false)
  const loading = ref(false)
  const currentTime = ref(0)
  const duration = ref(0)
  const volume = ref(0.8)
  const muted = ref(false)
  const resolved = shallowRef<Resolved | null>(null)
  const lyrics = shallowRef<LyricLine[]>([])
  const lyricLoading = ref(false)

  // 界面状态
  const showNowPlaying = ref(false)
  const showQueue = ref(false)
  /** 本次启动已经开始过播放（恢复的播放列表还没播放时为 false） */
  const started = ref(false)

  const current = computed<Song | null>(() => queue.value[index.value] ?? null)
  const lyricIndex = computed(() => currentLineIndex(lyrics.value, currentTime.value))

  const resolveCache = new SongResolutionCache((song, signal, failed) => api.resolve(song, signal, failed))
  let serverBase = getServerBase()
  let loadToken = 0
  let bufferToken = 0
  let preparationToken = 0
  let preparationOwner = 0
  let preparingKey = ''
  let preparingSongs: Song[] = []
  let preparingOffset = 0
  let prefetchToken = 0
  let plannedNext = ''
  let queuedNext = ''
  let recoveryAttempt = 0
  let wantPlay = false
  let playIntent = 0
  let stallTimer: ReturnType<typeof setTimeout> | undefined
  let errorStreak = 0
  let feedPage = 1
  let feedLoading = false
  let playbackHistory: string[] = []
  let historyCursor = -1
  let navigation: Navigation | undefined

  function resolveSong(song: Song, failed?: Song) {
    // 本地下载的文件直接播放，无需解析
    if (song.source === LOCAL_FILE) return Promise.resolve<Resolved>({ song, preview: false, switched: false })
    if (serverBase !== getServerBase()) {
      serverBase = getServerBase()
      resolveCache.clear()
      resetStandby()
    }
    return resolveCache.get(song, failed)
  }

  /** 全曲仍完整留在备用元素时直接采用，不延长解析缓存或过期地址的有效期。 */
  function bufferedResolution(song: Song, failed?: Song): Resolved | null {
    const res = standbyResolved
    if (failed || serverBase !== getServerBase() || standbyKey !== songKey(song)
      || !res || res.preview !== false || !standbyUrl || standbyUrl !== streamUrl(res.song)
      || standby.getAttribute('src') !== standbyUrl || standby.error || standby.readyState < 3
      || !Number.isFinite(standby.duration) || standby.duration <= 0 || incomplete(standby, song, res)) return null
    const ranges = standby.buffered
    return ranges.length === 1 && ranges.start(0) <= 0 && ranges.end(0) >= standby.duration ? res : null
  }

  function clearStallTimer() {
    clearTimeout(stallTimer)
    stallTimer = undefined
  }

  function setWantPlay(value: boolean) {
    wantPlay = value
    playIntent++
  }

  function pausePlayback() {
    setWantPlay(false)
    clearStallTimer()
    if (resolved.value) loading.value = false
    audio.pause()
  }

  function watchStall() {
    clearStallTimer()
    if (!wantPlay) return
    const token = loadToken
    const intent = playIntent
    stallTimer = setTimeout(() => {
      if (intent === playIntent) recoverPlayback(token, '音源响应超时')
    }, 12_000)
  }

  function resetStandby() {
    bufferToken++
    standbyUrl = ''
    standbyKey = ''
    standbySong = null
    standbyResolved = null
    standby.pause()
    standby.removeAttribute('src')
    standby.load()
  }

  async function load(i: number, autoplay = true, failed?: Song, resumeAt = 0, traversal?: Navigation) {
    const song = queue.value[i]
    if (!song) return
    if (songKey(song) === queuedNext) queuedNext = ''
    if (!traversal) {
      errorStreak = 0
      traversal = { direction: 1, attempted: new Set(), historyTarget: -1 }
    }
    traversal.attempted.add(songKey(song))
    navigation = traversal
    const token = ++loadToken
    preparationToken++
    preparingKey = ''
    preparingSongs = []
    prefetchToken++
    bufferToken++
    if (standbyKey && standbyKey !== songKey(song)) resetStandby()
    plannedNext = ''
    if (!failed) recoveryAttempt = 0
    setWantPlay(autoplay)
    clearStallTimer()
    // 首曲真正起播前只保留当前请求，避免下一首的换源和下载抢占连接。
    resolveCache.retainPending([song])
    started.value = true
    index.value = i
    resolved.value = null
    lyrics.value = []
    currentTime.value = 0
    duration.value = song.duration || 0
    loading.value = true
    audio.pause()
    audio.removeAttribute('src')
    audio.load()
    updateMediaSession(song)
    persist()

    try {
      const buffered = bufferedResolution(song, failed)
      const pendingResolution = buffered ? Promise.resolve(buffered) : resolveSong(song, failed)
      void loadLyric(song, token, pendingResolution)
      const res = await pendingResolution
      if (token !== loadToken) return
      resolved.value = res
      useUrl(streamUrl(res.song))
      if (rejectIncompleteActive()) return
      if (resumeAt > 0) {
        const targetAudio = audio
        const resume = () => {
          if (token !== loadToken || audio !== targetAudio) return
          const limit = Number.isFinite(targetAudio.duration) && targetAudio.duration > 0
            ? Math.max(0, targetAudio.duration - 1) : resumeAt
          try {
            targetAudio.currentTime = Math.min(resumeAt, limit)
            currentTime.value = targetAudio.currentTime
          } catch { /* 音源不支持定位时从头播放 */ }
        }
        if (targetAudio.readyState >= 1) resume()
        else targetAudio.addEventListener('loadedmetadata', resume, { once: true })
      }
      if (wantPlay) {
        const intent = playIntent
        watchStall()
        try {
          await audio.play()
        } catch (error) {
          if (token !== loadToken || intent !== playIntent) return
          if ((error as Error).name === 'NotAllowedError' || (error as Error).name === 'AbortError') {
            setWantPlay(false)
            playing.value = false
            loading.value = false
            clearStallTimer()
            return
          }
          throw error
        }
        if (token !== loadToken || intent !== playIntent) return
        useLibrary().addHistory(song)
      }
    } catch (e) {
      if (token !== loadToken) return
      loading.value = false
      if (resolved.value) recoverPlayback(token, (e as Error).message)
      else onFailed((e as Error).message)
    }
    if (context.value === 'feed' && i >= queue.value.length - 3) loadMoreFeed()
  }

  /** 地址过期、格式错误或取流失败时先给当前歌曲换一次源，再决定是否跳歌。 */
  function recoverPlayback(token: number, message?: string) {
    if (token !== loadToken || !current.value) return
    clearStallTimer()
    if (resolved.value && recoveryAttempt < 1 && current.value.source !== LOCAL_FILE) {
      recoveryAttempt++
      const failed = resolved.value.song
      const resumeAt = Math.max(0, audio.currentTime || currentTime.value)
      resetStandby()
      resolveCache.invalidate(failed)
      void load(index.value, wantPlay, failed, resumeAt, navigation)
      return
    }
    onFailed(message)
  }

  async function loadLyric(song: Song, token: number, pendingResolution?: Promise<Resolved>) {
    lyricLoading.value = true
    try {
      let { lyric } = await api.lyric(song)
      // 歌词只等待本次播放已需要的解析，不能重启被页面预热取消的旧曲目。
      if (!lyric && token === loadToken && pendingResolution) {
        const res = await pendingResolution.catch(() => null)
        if (token === loadToken && res?.switched) lyric = (await api.lyric(res.song)).lyric
      }
      if (token === loadToken) lyrics.value = lyric ? parseLyric(lyric) : []
    } catch {
      if (token === loadToken) lyrics.value = []
    } finally {
      if (token === loadToken) lyricLoading.value = false
    }
  }

  /** 切到指定地址：standby 已经缓冲好这首就直接换过去，否则在当前元素上加载 */
  function useUrl(url: string) {
    if (standbyUrl === url && !standby.error) {
      const old = audio
      audio = standby
      standby = old
      standbyUrl = ''
      standbyKey = ''
      standbySong = null
      standbyResolved = null
      old.pause()
      old.removeAttribute('src')
      old.load()
      audio.currentTime = 0
      if (isFinite(audio.duration) && audio.duration > 0) duration.value = audio.duration
      return
    }
    resetStandby()
    audio.removeAttribute('src')
    audio.load()
    audio.src = url
  }

  /** 让 standby 预先缓冲某首歌 */
  function buffer(song: Song): Promise<boolean> {
    const token = ++bufferToken
    return resolveSong(song).then((res) => {
      if (token !== bufferToken) return false
      if (current.value && songKey(current.value) === songKey(song) && !audio.paused) return true
      const url = streamUrl(res.song)
      if (standbyUrl === url || audio.getAttribute('src') === url) return true
      standbyUrl = url
      standbyKey = songKey(song)
      standbySong = song
      standbyResolved = res
      standby.preload = 'auto'
      standby.src = url
      standby.load()
      return true
    })
  }

  /** 个别音源没有 Preview 标记；浏览器拿到真实时长后再拦一次明显截短的片段。 */
  function incomplete(a: HTMLAudioElement, song: Song, res: Resolved) {
    if (song.source === LOCAL_FILE || a.readyState < 1 || !Number.isFinite(a.duration) || a.duration <= 0) return false
    const expected = Math.max(...[song.duration, res.song.duration].filter((value) => Number.isFinite(value) && value > 0), 0)
    return expected >= 60 && expected - a.duration >= 20 && a.duration < expected * 0.85
  }

  function rejectIncompleteActive() {
    if (!current.value || !resolved.value || !incomplete(audio, current.value, resolved.value)) return false
    audio.pause()
    recoverPlayback(loadToken, '音源时长不完整，暂不可播放')
    return true
  }

  function rejectIncompleteStandby() {
    if (!standbySong || !standbyResolved || !incomplete(standby, standbySong, standbyResolved)) return
    resolveCache.markUnavailable(standbySong)
    resetStandby()
    plannedNext = ''
    if (started.value) prefetchNext()
    else {
      preparingOffset++
      void prepareCandidates(preparationToken)
    }
  }

  /** 当前歌曲已起播后才给下一首预取，不让首曲和后台换源争抢。 */
  function prefetchNext() {
    if (!resolved.value || loading.value || !playing.value || !wantPlay) return
    const token = ++prefetchToken
    const currentLoad = loadToken
    void (async () => {
      const attempted = new Set<string>()
      for (let attempt = 0; attempt < Math.min(queue.value.length, 8); attempt++) {
        if (token !== prefetchToken || currentLoad !== loadToken || loading.value || !wantPlay) return
        const next = nextIndex(attempted)
        const nextSong = queue.value[next]
        if (!nextSong || next === index.value) return
        attempted.add(songKey(nextSong))
        resolveCache.retainPending([current.value!, nextSong])
        try {
          if (await buffer(nextSong) && token === prefetchToken && currentLoad === loadToken) plannedNext = songKey(nextSong)
          return
        } catch (error) {
          if ((error as Error).name === 'AbortError') return
          // 本轮 attempted 跳过已试过的候选，临时故障不写不可播缓存，继续准备后面的完整音源。
        }
      }
    })()
  }

  /** 列表到位即可调用；后台顺序寻找第一首完整音源并缓冲，不改变队列或播放意图。 */
  function prepareList(songs: Song[], start = 0): () => void {
    if (started.value || !songs.length) return () => {}
    const at = Math.max(0, Math.min(start, songs.length - 1))
    const candidates = Array.from({ length: Math.min(songs.length, 8) }, (_, offset) => songs[(at + offset) % songs.length])
    const key = songKey(candidates[0])
    // 推荐页旧的单曲 prepare 调用不能把完整候选列表缩窄；流式列表追加时可继续扩展。
    if (key === preparingKey && candidates.length >= preparingSongs.length) preparingSongs = candidates
    if (key !== preparingKey) {
      preparingKey = key
      preparingSongs = candidates
      preparingOffset = 0
      const token = ++preparationToken
      resetStandby()
      resolveCache.retainPending([candidates[0]])
      void prepareCandidates(token)
    }
    const token = preparationToken
    const owner = ++preparationOwner
    return () => {
      if (token !== preparationToken || owner !== preparationOwner) return
      preparationToken++
      preparingKey = ''
      preparingSongs = []
      if (!started.value) {
        resolveCache.retainPending([])
        resetStandby()
      }
    }
  }

  async function prepareCandidates(token: number) {
    for (; preparingOffset < preparingSongs.length; preparingOffset++) {
      if (token !== preparationToken || started.value) return
      const candidate = preparingSongs[preparingOffset]
      resolveCache.retainPending([candidate])
      try {
        await buffer(candidate)
        return
      } catch (error) {
        if ((error as Error).name === 'AbortError') return
      }
    }
    if (token === preparationToken) preparingKey = ''
  }

  /** 后台预先解析某首歌的播放地址（结果缓存）；withAudio 时同时缓冲音频（推荐页待播的歌） */
  function prepare(song: Song, withAudio = false) {
    // 页面已有同首曲的列表预热时，兼容单曲调用不接管它的清理所有权。
    if (withAudio) {
      if (preparingKey !== songKey(song)) prepareList([song])
    }
    else if (!loading.value || current.value && songKey(current.value) === songKey(song)) resolveSong(song).catch(() => {})
  }

  function onFailed(msg?: string) {
    clearStallTimer()
    loading.value = false
    errorStreak++
    // 媒体换源也失败后撤销坏地址；解析的临时错误则由本轮 attempted 集合限次，不写成永久不可播。
    if (resolved.value && current.value) {
      resolveCache.markUnavailable(current.value)
      if (songKey(resolved.value.song) !== songKey(current.value)) resolveCache.invalidate(resolved.value.song)
    }
    const next = selectIndex(navigation?.direction ?? 1, navigation?.attempted)
    if (!wantPlay || errorStreak >= 3 || queue.value.length <= 1 || next.index < 0) {
      playing.value = false
      pausePlayback()
      resolved.value = null
      audio.removeAttribute('src')
      audio.load()
      toast(msg ? `播放失败：${msg}` : '播放失败，请稍后重试')
      return
    }
    toast(navigation?.direction === -1 ? '当前歌曲无法播放，继续查找上一首' : '当前歌曲无法播放，已为你切到下一首')
    if (navigation) navigation.historyTarget = next.historyTarget
    void load(next.index, true, undefined, 0, navigation)
  }

  /** 只记录真正起播的曲目；解析、预取和快速切过的候选不属于已听历史。 */
  function rememberPlayingSong() {
    if (!current.value) return
    const key = songKey(current.value)
    const target = navigation?.historyTarget ?? -1
    if (target >= 0 && playbackHistory[target] === key) historyCursor = target
    else if (playbackHistory[historyCursor] !== key) {
      playbackHistory = playbackHistory.slice(0, historyCursor + 1)
      playbackHistory.push(key)
      if (playbackHistory.length > 500) playbackHistory.shift()
      historyCursor = playbackHistory.length - 1
    }
    if (navigation) navigation.historyTarget = historyCursor
  }

  function selectIndex(direction: 1 | -1, excluded = new Set<string>()): { index: number; historyTarget: number } {
    const len = queue.value.length
    const none = { index: -1, historyTarget: -1 }
    if (!len) return none
    const available = (song: Song) => !excluded.has(songKey(song)) && !resolveCache.isUnavailable(song)
    // 显式“下一首播放”优先于回退后的前向历史；后台预取不能覆盖用户的队列编辑。
    const queued = index.value + 1
    if (direction === 1 && queue.value[queued] && songKey(queue.value[queued]) === queuedNext && available(queue.value[queued])) {
      return { index: queued, historyTarget: -1 }
    }
    const currentKey = current.value && songKey(current.value)
    let from = historyCursor
    const target = navigation?.historyTarget ?? -1
    if (target >= 0 && playbackHistory[target] === currentKey) from = target
    else if (playbackHistory[historyCursor] !== currentKey) {
      // 新曲尚未起播时，上一首仍应回到最后听过的那首。
      from = direction === -1 ? historyCursor + 1 : playbackHistory.length
    }
    for (let h = from + direction; h >= 0 && h < playbackHistory.length; h += direction) {
      const i = queue.value.findIndex((song) => songKey(song) === playbackHistory[h])
      if (i >= 0 && i !== index.value && available(queue.value[i])) return { index: i, historyTarget: h }
    }
    const planned = queue.value.findIndex((song) => songKey(song) === plannedNext)
    if (direction === 1 && planned >= 0 && planned !== index.value && available(queue.value[planned])) return { index: planned, historyTarget: -1 }
    if (direction === 1 && mode.value === 'shuffle' && context.value !== 'feed' && len > 1) {
      const choices = queue.value.map((song, i) => ({ song, i })).filter(({ song, i }) => i !== index.value && available(song))
      if (!choices.length) return current.value && available(current.value) ? { index: index.value, historyTarget: -1 } : none
      const r = choices[Math.floor(Math.random() * choices.length)].i
      plannedNext = songKey(queue.value[r])
      return { index: r, historyTarget: -1 }
    }
    for (let offset = 1; offset <= len; offset++) {
      const i = (index.value + direction * offset + len) % len
      if (available(queue.value[i])) return { index: i, historyTarget: -1 }
    }
    return none
  }

  function nextIndex(excluded = new Set<string>()) {
    return selectIndex(1, excluded).index
  }

  function navigate(direction: 1 | -1) {
    const traversal: Navigation = {
      direction,
      attempted: new Set(current.value && queue.value.length > 1 ? [songKey(current.value)] : []),
      historyTarget: -1,
    }
    const next = selectIndex(direction, traversal.attempted)
    if (next.index < 0) return
    traversal.historyTarget = next.historyTarget
    errorStreak = 0
    void load(next.index, true, undefined, 0, traversal)
  }

  // ---------- 对外操作 ----------

  /** 播放一个列表，从 start 开始；source 为列表来源名称 */
  function playList(songs: Song[], start = 0, ctx: QueueContext = 'list', source = '') {
    if (!songs.length) return
    playbackHistory = []
    historyCursor = -1
    navigation = undefined
    queuedNext = ''
    queue.value = [...songs]
    context.value = ctx
    queueSource.value = source || (ctx === 'feed' ? '推荐' : '')
    if (ctx === 'feed') feedPage = 1
    else station.value = null
    let first = Math.max(0, Math.min(start, songs.length - 1))
    for (let offset = 0; offset < songs.length; offset++) {
      const candidate = (first + offset) % songs.length
      if (!resolveCache.isUnavailable(songs[candidate])) {
        first = candidate
        break
      }
    }
    load(first)
  }

  /** 开始收听听歌模式里的频道（以推荐流方式连续播放） */
  async function playStation(st: Station) {
    const songs = st.kind === 'local' ? familiarSongs() : await api.station(st.kind, st.id)
    if (!songs.length) throw new Error('这个模式暂时没有歌曲，先去听几首喜欢的歌吧')
    station.value = st
    playList(songs, 0, 'feed', st.name)
  }

  /** 熟悉模式：喜欢的歌 + 最近播放，随机打散 */
  function familiarSongs() {
    const lib = useLibrary()
    const seen = new Set<string>()
    const list = [...lib.data.likes, ...lib.data.history].filter((s) => {
      const k = songKey(s)
      if (seen.has(k) || s.source === LOCAL_FILE) return false
      seen.add(k)
      return true
    })
    for (let i = list.length - 1; i > 0; i--) {
      const j = Math.floor(Math.random() * (i + 1))
      ;[list[i], list[j]] = [list[j], list[i]]
    }
    return list
  }

  /** 退出频道，回到默认推荐流 */
  function leaveStation() {
    station.value = null
  }

  /** 播放单曲：已在队列中则跳过去，否则插入到当前歌曲之后 */
  function play(song: Song) {
    const i = queue.value.findIndex((s) => songKey(s) === songKey(song))
    if (i >= 0) return load(i)
    insertNext(song, false)
    load(index.value + 1)
  }

  function insertNext(song: Song, notify = true) {
    const list = queue.value.filter((s) => songKey(s) !== songKey(song))
    const cur = current.value
    const at = cur ? list.findIndex((s) => songKey(s) === songKey(cur)) + 1 : 0
    list.splice(at, 0, song)
    queue.value = list
    if (cur) index.value = at - 1
    if (context.value === 'feed') context.value = 'list'
    if (notify) toast('已添加到下一首播放')
    queuedNext = songKey(song)
    plannedNext = ''
    if (resolved.value) prefetchNext()
    persist()
  }

  function removeAt(i: number) {
    if (queue.value[i] && songKey(queue.value[i]) === queuedNext) queuedNext = ''
    if (i === index.value) {
      queue.value.splice(i, 1)
      if (queue.value.length) load(Math.min(i, queue.value.length - 1), playing.value)
      else clearQueue()
      return
    }
    queue.value.splice(i, 1)
    if (i < index.value) index.value--
    plannedNext = ''
    if (resolved.value) prefetchNext()
    persist()
  }

  function clearQueue() {
    loadToken++
    preparationToken++
    preparingKey = ''
    preparingSongs = []
    prefetchToken++
    bufferToken++
    plannedNext = ''
    playbackHistory = []
    historyCursor = -1
    navigation = undefined
    queuedNext = ''
    setWantPlay(false)
    clearStallTimer()
    resolveCache.retainPending([])
    for (const a of audios) {
      a.pause()
      a.removeAttribute('src')
      a.load()
    }
    standbyUrl = ''
    standbyKey = ''
    standbySong = null
    standbyResolved = null
    started.value = false
    queue.value = []
    index.value = -1
    resolved.value = null
    lyrics.value = []
    playing.value = false
    loading.value = false
    lyricLoading.value = false
    currentTime.value = 0
    duration.value = 0
    persist()
  }

  // ---------- 推荐页预览 ----------
  // 推荐页在还没开始收听推荐流时会展示推荐流的第一首（预览）。此时播放条、空格键、媒体键、
  // 任务栏播放器的播放 / 切歌都应作用于页面上展示的推荐流，而不是旧的播放列表（或空列表）。

  /** 推荐页准备好的推荐流歌曲 */
  const feedPreview = shallowRef<Song[]>([])
  /** 推荐页当前是否可见 */
  const previewActive = ref(false)
  const inPreview = () => previewActive.value && !started.value && context.value !== 'feed' && feedPreview.value.length > 0

  /** 从推荐流第 i 首开始播放 */
  function startPreview(i = 0) {
    const list = feedPreview.value
    if (!list.length) return
    station.value = null
    playList(list, (i + list.length) % list.length, 'feed')
  }

  function toggle() {
    if (inPreview()) return startPreview(0)
    if (!current.value) return
    if (loading.value && !resolved.value) {
      setWantPlay(!wantPlay)
      return
    }
    if (!audio.src || !resolved.value) {
      resolveCache.invalidateFailure(current.value)
      return load(index.value)
    }
    if (audio.paused) {
      setWantPlay(true)
      if (rejectIncompleteActive()) return
      watchStall()
      const token = loadToken
      const intent = playIntent
      audio.play().catch((error) => {
        if (token !== loadToken || intent !== playIntent) return
        if (error?.name === 'NotAllowedError' || error?.name === 'AbortError') {
          setWantPlay(false)
          playing.value = false
          loading.value = false
          clearStallTimer()
        } else recoverPlayback(token, error?.message)
      })
    } else {
      pausePlayback()
    }
  }

  function next() {
    if (inPreview()) return startPreview(1)
    advance()
  }

  /** 播完 / 出错时自动切到下一首（不受推荐页预览影响） */
  function advance() {
    navigate(1)
  }

  function prev() {
    if (inPreview()) return startPreview(-1)
    if (audio.currentTime > 5) {
      audio.currentTime = 0
      currentTime.value = 0
      return
    }
    navigate(-1)
  }

  function seek(t: number) {
    if (!isFinite(t)) return
    audio.currentTime = t
    currentTime.value = t
  }

  function setVolume(v: number) {
    volume.value = Math.max(0, Math.min(1, v))
    muted.value = volume.value === 0
  }

  function cycleMode() {
    const order: PlayMode[] = ['list', 'single', 'shuffle']
    mode.value = order[(order.indexOf(mode.value) + 1) % order.length]
    toast({ list: '列表循环', single: '单曲循环', shuffle: '随机播放' }[mode.value])
  }

  async function loadMoreFeed() {
    if (feedLoading) return
    feedLoading = true
    try {
      const st = station.value
      const more = !st ? await api.feed(++feedPage) : st.kind === 'local' ? familiarSongs() : await api.station(st.kind, st.id)
      const seen = new Set(queue.value.map(songKey))
      queue.value.push(...more.filter((s) => !seen.has(songKey(s))))
      prefetchNext()
    } catch { /* 下次再试 */ } finally {
      feedLoading = false
    }
  }

  // ---------- audio 事件 ----------

  /** 两个元素都监听，但只处理当前正在播放（active）的那个，后台缓冲的元素的事件忽略 */
  function onAudio(type: string, fn: () => void) {
    for (const a of audios) a.addEventListener(type, () => a === audio && fn())
  }
  onAudio('play', () => (playing.value = true))
  onAudio('pause', () => (playing.value = false))
  onAudio('playing', () => {
    if (rejectIncompleteActive()) return
    rememberPlayingSong()
    loading.value = false
    errorStreak = 0
    clearStallTimer()
    prefetchNext()
  })
  onAudio('waiting', () => {
    if (!wantPlay) return
    loading.value = true
    watchStall()
  })
  onAudio('canplay', () => (loading.value = false))
  onAudio('loadedmetadata', rejectIncompleteActive)
  for (const a of audios) {
    a.addEventListener('loadedmetadata', () => { if (a === standby) rejectIncompleteStandby() })
    a.addEventListener('durationchange', () => { if (a === standby) rejectIncompleteStandby() })
  }
  onAudio('timeupdate', () => (currentTime.value = audio.currentTime))
  onAudio('durationchange', () => {
    if (rejectIncompleteActive()) return
    if (isFinite(audio.duration) && audio.duration > 0) duration.value = audio.duration
  })
  onAudio('ended', () => {
    if (mode.value === 'single') {
      audio.currentTime = 0
      audio.play().catch(() => {})
    } else advance()
  })
  onAudio('error', () => {
    if (!audio.getAttribute('src') || !resolved.value) return
    loading.value = false
    recoverPlayback(loadToken)
  })

  // 必须在下面的 watch 之前恢复，否则 immediate watch 会先把空状态写回存储
  restore()

  // 恢复队列只在启动时预热，避免之后离开推荐页时抢占新页面的列表预热。
  if (current.value) onScopeDispose(prepareList(queue.value, index.value))
  watch(() => inPreview() ? feedPreview.value : null, (songs, _, onCleanup) => {
    if (songs) onCleanup(prepareList(songs))
  }, { immediate: true })

  watch([volume, muted], () => {
    for (const a of audios) {
      a.volume = volume.value
      a.muted = muted.value
    }
    persist()
  }, { immediate: true })
  watch(mode, () => {
    plannedNext = ''
    if (resolved.value) prefetchNext()
    persist()
  })

  // ---------- 系统媒体控制（媒体键、锁屏、蓝牙耳机） ----------

  function updateMediaSession(song: Song) {
    if (!('mediaSession' in navigator)) return
    navigator.mediaSession.metadata = new MediaMetadata({
      title: song.name,
      artist: song.artist,
      album: song.album,
      artwork: song.cover ? [{ src: coverUrl(song.cover), sizes: '512x512' }] : [],
    })
    document.title = `${song.name} - ${song.artist} | 开水音乐`
  }
  if ('mediaSession' in navigator) {
    const ms = navigator.mediaSession
    ms.setActionHandler('play', () => toggle())
    ms.setActionHandler('pause', pausePlayback)
    ms.setActionHandler('previoustrack', () => prev())
    ms.setActionHandler('nexttrack', () => next())
  }

  // ---------- 持久化（刷新后恢复队列，不自动播放） ----------

  function persist() {
    try {
      localStorage.setItem(STORE_KEY, JSON.stringify({
        queue: queue.value.slice(0, 500),
        index: index.value,
        context: context.value,
        queueSource: queueSource.value,
        station: station.value,
        mode: mode.value,
        volume: volume.value,
        muted: muted.value,
      }))
    } catch { /* ignore */ }
  }

  function restore() {
    try {
      const s = JSON.parse(localStorage.getItem(STORE_KEY) || 'null')
      if (!s) return
      queue.value = s.queue || []
      index.value = Math.min(s.index ?? -1, queue.value.length - 1)
      context.value = s.context || 'list'
      queueSource.value = s.queueSource || ''
      station.value = s.station || null
      mode.value = s.mode || 'list'
      volume.value = s.volume ?? 0.8
      muted.value = !!s.muted
      if (current.value) {
        duration.value = current.value.duration || 0
        updateMediaSession(current.value)
        loadLyric(current.value, loadToken)
      }
    } catch { /* ignore */ }
  }

  return {
    queue, index, context, mode, playing, loading, currentTime, duration, volume, muted,
    resolved, lyrics, lyricIndex, lyricLoading, showNowPlaying, showQueue, current,
    playList, play, insertNext, removeAt, clearQueue, toggle, next, prev, seek, setVolume, cycleMode,
    load, loadMoreFeed, queueSource, station, playStation, leaveStation, feedPreview, previewActive, startPreview, prepare, prepareList, started,
  }
})

// 后端接口封装。PC 版与后端同源；手机 / 电视版可在设置中填写局域网内 PC 的服务地址。
import type {
  DetailKind, Home, LibraryData, PluginCapability, PluginInstallSource, PluginStatus, Resolved, SavedPlaylist,
  SearchChunk, SearchType, Song, SourceCatalog, Station,
} from '@/types'

const BASE_KEY = 'kaishui.serverBase'

export class ApiError extends Error {
  constructor(message: string, readonly status: number, readonly retryable = false) {
    super(message)
    this.name = 'ApiError'
  }
}

export function getServerBase(): string {
  try {
    return localStorage.getItem(BASE_KEY) || ''
  } catch {
    return ''
  }
}

export function setServerBase(base: string) {
  try {
    if (base) localStorage.setItem(BASE_KEY, base.replace(/\/+$/, ''))
    else localStorage.removeItem(BASE_KEY)
  } catch { /* 忽略存储不可用 */ }
}

function url(path: string, params?: Record<string, string | number | undefined>) {
  const qs = new URLSearchParams()
  for (const [k, v] of Object.entries(params || {})) {
    if (v !== undefined && v !== '') qs.set(k, String(v))
  }
  const q = qs.toString()
  return `${getServerBase()}/api${path}${q ? `?${q}` : ''}`
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return value !== null && typeof value === 'object' && !Array.isArray(value)
}

function isResolved(value: unknown): value is Resolved {
  if (!isRecord(value) || !isRecord(value.song)) return false
  return typeof value.song.id === 'string' && value.song.id.trim().length > 0
    && typeof value.song.source === 'string' && value.song.source.trim().length > 0
    && typeof value.preview === 'boolean' && typeof value.switched === 'boolean'
    && (value.expires_at === undefined || typeof value.expires_at === 'number' && Number.isFinite(value.expires_at))
}

const PLUGIN_CAPABILITIES: readonly string[] = ['search', 'stream', 'lyric'] satisfies PluginCapability[]

/** 插件状态来自插件自报的信息；Go 的空切片会编码成 null，这里统一成数组，缺少 ID 的条目视为无效 */
function toPluginStatus(value: unknown): PluginStatus | null {
  if (!isRecord(value) || typeof value.id !== 'string' || !value.id) return null
  const caps = Array.isArray(value.capabilities) ? value.capabilities : []
  return {
    ...(value as unknown as PluginStatus),
    name: typeof value.name === 'string' && value.name.trim() ? value.name : value.id,
    enabled: value.enabled === true,
    capabilities: caps.filter((c): c is PluginCapability => typeof c === 'string' && PLUGIN_CAPABILITIES.includes(c)),
    installed_at: typeof value.installed_at === 'number' && Number.isFinite(value.installed_at) ? value.installed_at : 0,
  }
}

function pluginStatus(value: unknown): PluginStatus {
  const status = toPluginStatus(value)
  if (!status) throw new ApiError('插件服务响应异常，请重试', 200, true)
  return status
}

function pluginList(value: unknown): { plugins: PluginStatus[] } {
  const list = isRecord(value) && Array.isArray(value.plugins) ? value.plugins : []
  return { plugins: list.map(toPluginStatus).filter((p): p is PluginStatus => p !== null) }
}

async function request<T>(path: string, init?: RequestInit & { params?: Record<string, string | number | undefined> }): Promise<T> {
  let res: Response
  try {
    res = await fetch(url(path, init?.params), {
      ...init,
      headers: init?.body ? { 'Content-Type': 'application/json' } : undefined,
    })
  } catch (error) {
    if (init?.signal?.aborted || (error as Error)?.name === 'AbortError') throw error
    throw new ApiError('网络连接暂时失败，请重试', 0, true)
  }
  let data: unknown
  try {
    data = await res.json()
  } catch (error) {
    if (init?.signal?.aborted || (error as Error)?.name === 'AbortError') throw error
    // 连接成功后正文也可能中断；不能把它变成可缓存的空成功结果。
    throw new ApiError('服务响应暂时异常，请重试', res.status, true)
  }
  if (!res.ok) {
    const failure = isRecord(data) ? data : {}
    throw new ApiError(typeof failure.error === 'string' && failure.error || `请求失败 (${res.status})`, res.status,
      failure.retryable === true || res.status === 429 || res.status === 503)
  }
  return data as T
}

const post = <T>(path: string, body: unknown) => request<T>(path, { method: 'POST', body: JSON.stringify(body) })

export const api = {
  sources: () => request<SourceCatalog>('/sources'),
  home: () => request<Home>('/home'),
  feed: (page: number) => request<Song[]>('/feed', { params: { page } }),
  stations: () => request<{ common: Station[]; more: Station[] }>('/stations'),
  station: (kind: string, id: string) => request<Song[]>('/station', { params: { kind, id } }),
  detail: (kind: DetailKind, source: string, id: string) =>
    request<Song[]>('/detail', { params: { kind, source, id } }),
  /** 流式搜索：各平台同时搜索，哪个先返回就先回调，全部结束后 Promise 完成 */
  async search(q: string, type: SearchType, onChunk: (c: SearchChunk) => void, signal?: AbortSignal) {
    const res = await fetch(url('/search', { q, type }), { signal })
    if (!res.ok) {
      const data = await res.json().catch(() => ({}))
      throw new Error((data as { error?: string }).error || `请求失败 (${res.status})`)
    }
    const reader = res.body!.pipeThrough(new TextDecoderStream()).getReader()
    let buffer = ''
    for (;;) {
      const { done, value } = await reader.read()
      if (done) return
      buffer += value
      const lines = buffer.split('\n')
      buffer = lines.pop()!
      for (const line of lines) if (line) onChunk(JSON.parse(line))
    }
  },

  async resolve(song: Song, signal?: AbortSignal, failed?: Song): Promise<Resolved> {
    const result = await request<unknown>('/resolve', {
      method: 'POST', signal, body: JSON.stringify({ ...song, failed }),
    })
    if (!isResolved(result)) throw new ApiError('音源解析响应异常，请重试', 200, true)
    return result
  },
  lyric: (song: Song) => post<{ lyric: string }>('/lyric', song),

  library: () => request<LibraryData>('/library'),
  like: (song: Song, liked: boolean) => post<LibraryData>('/library/like', { song, liked }),
  addHistory: (song: Song) => post<LibraryData>('/library/history', song),
  clearHistory: () => request<LibraryData>('/library/history', { method: 'DELETE' }),
  savePlaylist: (playlist: SavedPlaylist, saved: boolean) => post<LibraryData>('/library/playlist', { playlist, saved }),
  createPlaylist: (name: string) => post<LibraryData>('/library/created', { name }),
  deletePlaylist: (id: string) => request<LibraryData>(`/library/created/${encodeURIComponent(id)}`, { method: 'DELETE' }),
  setPlaylistSong: (id: string, song: Song, add: boolean) =>
    post<LibraryData>(`/library/created/${encodeURIComponent(id)}/songs`, { song, add }),

  download: (song: Song) => post<{ filename: string; skipped: boolean; warning?: string }>('/download', song),
  downloads: () => request<{ dir: string; files: { name: string; size: number; mtime: number }[] }>('/downloads'),
  openDownloads: () => post<{ dir: string }>('/downloads/open', {}),

  settings: () => request<{ downloadDir: string; dataDir: string; version: string }>('/settings'),
  saveSettings: (s: { downloadDir: string }) => post<{ downloadDir: string }>('/settings', s),

  // 音源插件。安装、删除、启停只允许在运行服务的电脑上操作，其它设备会收到 403 和服务端的说明
  plugins: async () => pluginList(await request<unknown>('/plugins')),
  /** 只发送 code 或 url 其中一个字段 */
  installPlugin: async (from: PluginInstallSource) =>
    pluginStatus(await post<unknown>('/plugins',
      'code' in from && typeof from.code === 'string' ? { code: from.code } : { url: (from as { url: string }).url })),
  removePlugin: async (id: string) =>
    pluginList(await request<unknown>(`/plugins/${encodeURIComponent(id)}`, { method: 'DELETE' })),
  setPluginEnabled: async (id: string, enabled: boolean) =>
    pluginStatus(await post<unknown>(`/plugins/${encodeURIComponent(id)}/enabled`, { enabled })),
}

/** 本地下载文件的虚拟来源，id 为下载目录内的相对路径 */
export const LOCAL_FILE = 'localfile'

/** 音频流地址，供 <audio> 直接播放 */
export function streamUrl(song: Song) {
  if (song.source === LOCAL_FILE) return localFileUrl(song.id)
  return url('/stream', {
    id: song.id,
    source: song.source,
    name: song.name,
    artist: song.artist,
    album: song.album,
    duration: song.duration,
    extra: song.extra ? JSON.stringify(song.extra) : undefined,
  })
}

export function localFileUrl(name: string) {
  return url('/downloads/file', { name })
}

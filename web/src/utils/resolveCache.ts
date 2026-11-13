import type { Resolved, Song } from '@/types'
import { songKey } from './format'

type Entry = {
  promise: Promise<Resolved>
  controller: AbortController
  pending: boolean
  expiresAt: number
  error?: Error
}

export class FullTrackUnavailableError extends Error {
  constructor() {
    super('暂未找到可播放的完整音源')
    this.name = 'FullTrackUnavailableError'
  }
}

/** 解析与预取共用请求，只保存完整音源；可重试的临时故障不记为歌曲不可用。 */
export class SongResolutionCache {
  private entries = new Map<string, Entry>()

  constructor(
    private loader: (song: Song, signal: AbortSignal, failed?: Song) => Promise<Resolved>,
    private max = 64,
  ) {}

  get(song: Song, failed?: Song): Promise<Resolved> {
    const key = songKey(song)
    if (failed) this.invalidate(song)
    const cached = this.entries.get(key)
    if (cached && cached.expiresAt > Date.now()) {
      this.entries.delete(key)
      this.entries.set(key, cached)
      return cached.promise
    }
    if (cached) this.invalidate(song)

    const controller = new AbortController()
    const entry: Entry = { controller, pending: true, expiresAt: Infinity, promise: undefined! }
    const timeout = setTimeout(() => controller.abort(), 15_000)
    entry.promise = this.loadComplete(song, controller.signal, failed).then((result) => {
      entry.pending = false
      entry.expiresAt = Math.min(result.expires_at ?? Infinity, Date.now() + 180_000)
      return result
    }).catch((error) => {
      // 被替换的旧请求不能删掉新请求。
      if (this.entries.get(key) === entry) {
        if (controller.signal.aborted || error?.name === 'AbortError' || error?.retryable === true) this.entries.delete(key)
        else {
          entry.pending = false
          entry.error = error instanceof Error ? error : new Error(String(error))
          entry.expiresAt = Date.now() + 15_000
        }
      }
      throw error
    }).finally(() => clearTimeout(timeout))
    this.entries.set(key, entry)
    while (this.entries.size > this.max) {
      const oldest = this.entries.keys().next().value!
      this.entries.get(oldest)!.controller.abort()
      this.entries.delete(oldest)
    }
    return entry.promise
  }

  private async loadComplete(song: Song, signal: AbortSignal, failed?: Song): Promise<Resolved> {
    let result = await this.loader(song, signal, failed)
    // 兼容旧服务端：客户端从不播放、缓冲或保存试听结果，再请求一次排除该音源。
    if (result.preview && !failed && !signal.aborted) result = await this.loader(song, signal, result.song)
    if (signal.aborted) throw new DOMException('解析已取消', 'AbortError')
    if (result.preview) throw new FullTrackUnavailableError()
    return result
  }

  isUnavailable(song: Song) {
    const entry = this.entries.get(songKey(song))
    return !!entry?.error && entry.expiresAt > Date.now()
  }

  invalidateFailure(song: Song) {
    if (this.entries.get(songKey(song))?.error) this.invalidate(song)
  }

  /** 媒体元数据发现隐藏试听时，撤销先前解析成功的结果并短暂跳过该曲。 */
  markUnavailable(song: Song) {
    this.invalidate(song)
    const error = new FullTrackUnavailableError()
    const promise = Promise.reject<Resolved>(error)
    void promise.catch(() => {})
    this.entries.set(songKey(song), {
      promise, error, controller: new AbortController(), pending: false, expiresAt: Date.now() + 15_000,
    })
    while (this.entries.size > this.max) {
      const oldest = this.entries.keys().next().value!
      this.entries.get(oldest)!.controller.abort()
      this.entries.delete(oldest)
    }
  }

  invalidate(song: Song) {
    const key = songKey(song)
    this.entries.get(key)?.controller.abort()
    this.entries.delete(key)
  }

  retainPending(songs: Song[]) {
    const keep = new Set(songs.map(songKey))
    for (const [key, entry] of this.entries) {
      if (entry.pending && !keep.has(key)) {
        entry.controller.abort()
        this.entries.delete(key)
      }
    }
  }

  clear() {
    for (const entry of this.entries.values()) entry.controller.abort()
    this.entries.clear()
  }
}

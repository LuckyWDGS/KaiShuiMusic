import { after, before, test } from 'node:test'
import assert from 'node:assert/strict'
import { createServer } from 'vite'

let server, SongResolutionCache, FullTrackUnavailableError
const song = { id: '1', source: 'soda', name: '测试', artist: '原唱' }
const resolved = (extra = {}) => ({ song, preview: false, switched: false, ...extra })

before(async () => {
  server = await createServer({ server: { middlewareMode: true, hmr: false, ws: false, watch: null }, appType: 'custom' })
  ;({ SongResolutionCache, FullTrackUnavailableError } = await server.ssrLoadModule('/src/utils/resolveCache.ts'))
})
after(async () => { await server.close() })

test('预取与实际播放共用一次请求', async () => {
  let calls = 0, finish
  const cache = new SongResolutionCache(() => {
    calls++
    return new Promise((resolve) => { finish = resolve })
  })
  const first = cache.get(song)
  const second = cache.get(song)
  assert.equal(first, second)
  finish(resolved())
  await first
  assert.equal(calls, 1)
  cache.clear()
})

test('旧服务端返回试听时排除该音源，缓存得到的完整版本', async () => {
  const calls = []
  const previewSong = { ...song, source: 'qq', id: 'preview' }
  const cache = new SongResolutionCache(async (_, __, failed) => {
    calls.push(failed)
    return failed ? resolved() : resolved({ song: previewSong, preview: true })
  })
  assert.equal((await cache.get(song)).preview, false)
  assert.equal((await cache.get(song)).preview, false)
  assert.deepEqual(calls, [undefined, previewSong])
  cache.clear()
})

test('连续返回试听时拒绝播放，短暂记忆无完整音源且不会缓存试听', async () => {
  let calls = 0
  const cache = new SongResolutionCache(async () => {
    calls++
    return resolved({ preview: true })
  })
  await assert.rejects(cache.get(song), FullTrackUnavailableError)
  await assert.rejects(cache.get(song), FullTrackUnavailableError)
  assert.equal(cache.isUnavailable(song), true)
  assert.equal(calls, 2, '失败缓存命中后不应再次解析')
  cache.invalidateFailure(song)
  await assert.rejects(cache.get(song), FullTrackUnavailableError)
  assert.equal(calls, 4, '显式重试应跳过失败缓存')
  cache.clear()
})

test('暂不可用的结果 15 秒后重新解析，成功结果不被失败失效操作清除', async () => {
  let calls = 0
  const originalNow = Date.now
  let now = originalNow()
  Date.now = () => now
  const cache = new SongResolutionCache(async () => {
    if (++calls === 1) throw new Error('unavailable')
    return resolved()
  })
  try {
    await assert.rejects(cache.get(song), /unavailable/)
    now += 14_999
    await assert.rejects(cache.get(song), /unavailable/)
    assert.equal(calls, 1)
    now += 1
    assert.equal(cache.isUnavailable(song), false)
    await cache.get(song)
    cache.invalidateFailure(song)
    await cache.get(song)
    assert.equal(calls, 2)
  } finally {
    Date.now = originalNow
    cache.clear()
  }
})

test('完整音源达到服务端有效期后重新解析', async () => {
  let calls = 0
  const cache = new SongResolutionCache(async () => {
    calls++
    return resolved({ expires_at: calls === 1 ? Date.now() - 1 : Date.now() + 60_000 })
  })
  await cache.get(song)
  await cache.get(song)
  assert.equal(calls, 2)
  cache.clear()
})

test('媒体实际时长揭示隐藏试听后撤销成功缓存，显式重试可恢复', async () => {
  let calls = 0
  const cache = new SongResolutionCache(async () => { calls++; return resolved() })
  await cache.get(song)
  cache.markUnavailable(song)
  assert.equal(cache.isUnavailable(song), true)
  await assert.rejects(cache.get(song), FullTrackUnavailableError)
  assert.equal(calls, 1)
  cache.invalidateFailure(song)
  await cache.get(song)
  assert.equal(calls, 2)
  cache.clear()
})

test('取消的旧请求不会删除新的重试结果', async () => {
  let calls = 0
  const cache = new SongResolutionCache((_, signal) => {
    if (++calls === 1) return new Promise((_, reject) => {
      signal.addEventListener('abort', () => reject(new DOMException('canceled', 'AbortError')))
    })
    return Promise.resolve(resolved())
  })
  const first = cache.get(song)
  const oldRejected = assert.rejects(first, { name: 'AbortError' })
  const fresh = cache.get(song, song)
  await oldRejected
  assert.equal(cache.isUnavailable(song), false, '取消不能被记为歌曲不可用')
  await fresh
  await cache.get(song)
  assert.equal(calls, 2)
  cache.clear()
})

test('快速切歌只保留当前及相邻歌曲的请求', async () => {
  const signals = new Map()
  const cache = new SongResolutionCache((song, signal) => {
    signals.set(song.id, signal)
    return new Promise((_, reject) => signal.addEventListener('abort', () => reject(new DOMException('canceled', 'AbortError'))))
  })
  const old = cache.get(song).catch(() => {})
  const next = { ...song, id: '2' }
  const keep = cache.get(next).catch(() => {})
  cache.retainPending([next])
  assert.equal(signals.get('1').aborted, true)
  assert.equal(signals.get('2').aborted, false)
  cache.clear()
  await Promise.all([old, keep])
})

test('缓存有容量限制，淘汰时取消请求', async () => {
  const signals = []
  const cache = new SongResolutionCache((_, signal) => {
    signals.push(signal)
    return new Promise((_, reject) => signal.addEventListener('abort', () => reject(new DOMException('canceled', 'AbortError'))))
  }, 1)
  const first = cache.get(song).catch(() => {})
  const second = cache.get({ ...song, id: '2' }).catch(() => {})
  assert.equal(signals[0].aborted, true)
  assert.equal(signals[1].aborted, false)
  cache.clear()
  await Promise.all([first, second])
})

test('可重试的上游临时故障不标记歌曲不可播，用户下一次请求可立即重试', async () => {
  let calls = 0
  const cache = new SongResolutionCache(async () => {
    if (++calls === 1) throw Object.assign(new Error('上游请求超时'), { retryable: true })
    return resolved()
  })
  try {
    await assert.rejects(cache.get(song), /上游请求超时/)
    assert.equal(cache.isUnavailable(song), false)
    assert.equal((await cache.get(song)).preview, false)
    assert.equal(calls, 2)
  } finally { cache.clear() }
})

test('取消后的旧请求迟到普通错误，也不能覆盖重新解析成功的结果', async () => {
  let calls = 0, rejectOld
  const cache = new SongResolutionCache(async () => {
    if (++calls === 1) return new Promise((_, reject) => { rejectOld = reject })
    return resolved()
  })
  const old = cache.get(song)
  const oldRejected = assert.rejects(old, /旧请求失败/)
  cache.retainPending([])
  await cache.get(song)
  rejectOld(new Error('旧请求失败'))
  await oldRejected
  await cache.get(song)
  assert.equal(cache.isUnavailable(song), false)
  assert.equal(calls, 2)
  cache.clear()
})

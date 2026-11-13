import { after, afterEach, before, beforeEach, test } from 'node:test'
import assert from 'node:assert/strict'
import { createServer } from 'vite'
import { createPinia, setActivePinia } from 'pinia'
import { nextTick } from 'vue'

let server, api, usePlayer, player
let audios = [], history = []
const storage = new Map()
const flush = async () => {
  for (let i = 0; i < 6; i++) await new Promise((resolve) => setImmediate(resolve))
  await nextTick()
}
const song = (id) => ({ id, source: 'soda', name: `歌曲 ${id}`, artist: '原唱', album: '', cover: '', duration: 180 })
const result = (song) => ({ song, preview: false, switched: false })
const timeRanges = (...ranges) => ({
  length: ranges.length,
  start: (i) => ranges[i][0],
  end: (i) => ranges[i][1],
})

class FakeAudio extends EventTarget {
  _src = ''
  paused = true
  currentTime = 0
  duration = 180
  readyState = 1
  buffered = timeRanges()
  error = null
  loadCalls = 0
  playCalls = 0
  playImpl
  pendingPlayReject
  constructor() { super(); audios.push(this) }
  get src() { return this._src }
  set src(value) { this._src = value; this.error = null }
  getAttribute(name) { return name === 'src' ? this._src : null }
  removeAttribute(name) { if (name === 'src') this._src = '' }
  load() { this.loadCalls++; this.error = null; this.currentTime = 0 }
  pause() {
    if (this.paused) return
    this.paused = true
    this.dispatchEvent(new Event('pause'))
    this.pendingPlayReject?.(new DOMException('play interrupted by pause', 'AbortError'))
    this.pendingPlayReject = undefined
  }
  play() {
    this.playCalls++
    this.paused = false
    this.dispatchEvent(new Event('play'))
    if (this.playImpl) return this.playImpl()
    this.dispatchEvent(new Event('playing'))
    return Promise.resolve()
  }
}

before(async () => {
  globalThis.Audio = FakeAudio
  globalThis.localStorage = {
    getItem: (key) => storage.get(key) ?? null,
    setItem: (key, value) => storage.set(key, value),
    removeItem: (key) => storage.delete(key),
  }
  globalThis.document = { title: '' }
  globalThis.window = { setTimeout: (fn, ms) => { const timer = setTimeout(fn, ms); timer.unref(); return timer } }
  server = await createServer({ server: { middlewareMode: true, hmr: false, ws: false, watch: null }, appType: 'custom' })
  ;({ api } = await server.ssrLoadModule('/src/api/index.ts'))
  ;({ usePlayer } = await server.ssrLoadModule('/src/stores/player.ts'))
})

beforeEach(() => {
  storage.clear()
  audios = []
  history = []
  setActivePinia(createPinia())
  api.resolve = async (song) => result(song)
  api.lyric = async () => ({ lyric: '' })
  api.feed = async () => []
  api.addHistory = async (song) => {
    history.push(song.id)
    return { likes: [], history: [], playlists: [], created: [] }
  }
  player = usePlayer()
})
afterEach(async () => { player.clearQueue(); await flush(); player.$dispose() })
after(async () => { await server.close() })

test('随机播放实际使用提前缓冲的下一首', async () => {
  player.mode = 'shuffle'
  const originalRandom = Math.random
  Math.random = () => 0.4
  try {
    player.playList([song('a'), song('b'), song('c')])
    await flush()
    const standby = audios.find((audio) => audio.paused && audio.src)
    assert.ok(standby, '应预先缓冲下一首')
    const preparedId = new URL(standby.src, 'http://localhost').searchParams.get('id')
    Math.random = () => 0.9
    player.next()
    await flush()
    assert.equal(player.current.id, preparedId)
    assert.equal(standby.paused, false, '应直接采用备用音频元素')
  } finally { Math.random = originalRandom }
})

test('全曲已缓冲且解析过期时直接交换备用音频，不新增解析或重载音频', async () => {
  const originalNow = Date.now
  let now = originalNow()
  Date.now = () => now
  let calls = 0
  const expiresAt = now + 180_000
  const prepared = { ...result(song('ready')), expires_at: expiresAt }
  api.resolve = async () => { calls++; return prepared }
  try {
    const stop = player.prepareList([song('ready')])
    await flush()
    const warmed = audios.find((audio) => audio.src)
    warmed.readyState = 4
    warmed.buffered = timeRanges([0, warmed.duration])
    const loads = warmed.loadCalls
    now += 181_000

    player.playList([song('ready')])
    await flush()
    assert.equal(calls, 1, '完整音频仍在备用元素中时不重新解析已过期地址')
    assert.equal(warmed.paused, false)
    assert.equal(warmed.loadCalls, loads, '不能重设已下载完整的备用音频')
    assert.equal(player.resolved.expires_at, expiresAt, '不能延长原解析有效期')
    assert.equal(player.loading, false)
    assert.deepEqual(history, ['ready'])
    stop()
    assert.equal(warmed.paused, false, '旧预热清理不能影响已起播的备用元素')
  } finally { Date.now = originalNow }
})

test('过期全曲备用音频用于下一首，之后播放错误仍换源并恢复进度', async () => {
  const originalNow = Date.now
  let now = originalNow()
  Date.now = () => now
  const calls = []
  api.resolve = async (current, _, failed) => {
    calls.push({ id: current.id, failed: failed?.id })
    return {
      ...result(failed ? { ...current, id:'recovered', source:'qq' } : current),
      switched: !!failed, expires_at: now + 180_000,
    }
  }
  try {
    player.playList([song('a'), song('b')])
    await flush()
    const warmed = audios.find((audio) => audio.paused && audio.src)
    warmed.readyState = 4
    warmed.buffered = timeRanges([0, warmed.duration])
    now += 181_000
    player.next()
    await flush()
    assert.equal(calls.filter((call) => call.id === 'b').length, 1)
    assert.equal(warmed.paused, false)
    assert.deepEqual(history, ['a', 'b'])

    warmed.currentTime = 47.5
    warmed.dispatchEvent(new Event('error'))
    await flush()
    assert.deepEqual(calls.filter((call) => call.id === 'b'), [
      { id:'b', failed:undefined }, { id:'b', failed:'b' },
    ])
    assert.equal(player.current.id, 'b')
    assert.equal(player.resolved.song.id, 'recovered')
    assert.equal(player.currentTime, 47.5)
    assert.equal(player.playing, true)
  } finally { Date.now = originalNow }
})

for (const fixture of [
  { name:'只缓冲开头', ranges:[[0, 30]] },
  { name:'缓冲区中间有空隙', ranges:[[0, 70], [100, 180]] },
  { name:'缓冲区缺少开头', ranges:[[10, 180]] },
  { name:'实际时长未知', ranges:[[0, 180]], duration:NaN },
  { name:'实际时长揭示隐藏试听', ranges:[[0, 60]], duration:60 },
  { name:'媒体已有错误', ranges:[[0, 180]], error:{ code:2 } },
  { name:'只有元数据尚未可播放', ranges:[[0, 180]], readyState:1 },
  { name:'备用结果被标记试听', ranges:[[0, 180]], preview:true },
]) test(`过期备用音频${fixture.name}时仍重新解析，不走完整缓冲捷径`, async () => {
  const originalNow = Date.now
  let now = originalNow()
  Date.now = () => now
  let calls = 0
  const prepared = { ...result(song('guarded')), expires_at:now + 180_000 }
  api.resolve = async () => ++calls === 1 ? prepared
    : { ...result({ ...song('guarded'), id:'fresh', source:'qq' }), switched:true, expires_at:now + 180_000 }
  try {
    player.prepareList([song('guarded')])
    await flush()
    const warmed = audios.find((audio) => audio.src)
    warmed.readyState = fixture.readyState ?? 4
    warmed.duration = fixture.duration ?? 180
    warmed.buffered = timeRanges(...fixture.ranges)
    warmed.error = fixture.error ?? null
    if (fixture.preview) prepared.preview = true
    now += 181_000
    player.playList([song('guarded')])
    await flush()
    assert.equal(calls, 2)
    assert.equal(player.resolved.song.id, 'fresh')
    assert.equal(warmed.paused, true, '有疑问的备用音频不能作为过期完整音频复用')
    assert.equal(player.playing, true)
  } finally { Date.now = originalNow }
})

test('更换服务基址后不复用旧服务的过期完整备用音频', async () => {
  const originalNow = Date.now
  let now = originalNow()
  Date.now = () => now
  let calls = 0
  api.resolve = async (current) => { calls++; return { ...result(current), expires_at:now + 180_000 } }
  try {
    player.prepareList([song('base')])
    await flush()
    const warmed = audios.find((audio) => audio.src)
    warmed.readyState = 4
    warmed.buffered = timeRanges([0, warmed.duration])
    storage.set('kaishui.serverBase', 'http://new-server.local:8686')
    now += 181_000
    player.playList([song('base')])
    await flush()
    assert.equal(calls, 2)
    assert.equal(warmed.paused, true)
    assert.ok(audios.find((audio) => !audio.paused).src.startsWith('http://new-server.local:8686/api/stream?'))
  } finally { Date.now = originalNow }
})

test('显式失败音源恢复必须重新解析，不能复用完整备用音频', async () => {
  const calls = []
  api.resolve = async (current, _, failed) => {
    calls.push(failed?.id)
    return { ...result(failed ? { ...current, id:'fresh', source:'qq' } : current), switched:!!failed }
  }
  player.prepareList([song('failed')])
  await flush()
  const warmed = audios.find((audio) => audio.src)
  warmed.readyState = 4
  warmed.buffered = timeRanges([0, warmed.duration])
  player.queue = [song('failed')]
  await player.load(0, true, song('failed'))
  await flush()
  assert.deepEqual(calls, [undefined, 'failed'])
  assert.equal(player.resolved.song.id, 'fresh')
  assert.equal(warmed.paused, true)
})

test('播放失败先给当前歌曲换源，再次失败才停止', async () => {
  const calls = []
  api.resolve = async (original, _, failed) => {
    calls.push(failed?.id)
    return { ...result({ ...original, source: 'qq', id: failed ? 'good' : 'bad' }), switched: true }
  }
  player.playList([song('original')])
  await flush()
  audios.find((audio) => !audio.paused).dispatchEvent(new Event('error'))
  await flush()
  assert.equal(player.current.id, 'original')
  assert.equal(player.resolved.song.id, 'good')
  assert.deepEqual(calls, [undefined, 'bad'])
  audios.find((audio) => !audio.paused).dispatchEvent(new Event('error'))
  await flush()
  assert.equal(player.playing, false)
  assert.equal(player.loading, false)
  assert.equal(calls.length, 2)
})

test('切歌后旧的预取结果不能覆盖新的备用缓冲', async () => {
  const releases = []
  api.resolve = async (current) => {
    if (current.id === 'b') return new Promise((resolve) => { releases.push(() => resolve(result(current))) })
    return result(current)
  }
  player.playList([song('a'), song('b'), song('c')])
  await flush()
  player.play(song('c'))
  await flush()
  for (const release of releases) release()
  await flush()
  const standby = audios.find((audio) => audio.paused && audio.src)
  assert.ok(standby)
  assert.equal(new URL(standby.src, 'http://localhost').searchParams.get('id'), 'a')
})

test('解析中清空队列，不会被旧请求重新启动播放', async () => {
  let release
  api.resolve = (current) => new Promise((resolve) => { release = () => resolve(result(current)) })
  player.playList([song('a')])
  await flush()
  player.clearQueue()
  release()
  await flush()
  assert.equal(player.current, null)
  assert.equal(player.loading, false)
  assert.equal(player.playing, false)
  assert.equal(audios.reduce((sum, audio) => sum + audio.playCalls, 0), 0)
})

test('解析期间暂停会保留用户的暂停意图', async () => {
  let release
  api.resolve = (current) => new Promise((resolve) => { release = () => resolve(result(current)) })
  player.playList([song('a')])
  await flush()
  player.toggle()
  release()
  await flush()
  assert.equal(player.playing, false)
  assert.equal(audios.reduce((sum, audio) => sum + audio.playCalls, 0), 0)
  player.toggle()
  await flush()
  assert.equal(player.playing, true)
})

test('切歌后旧 play Promise 不写历史、不再预取', async () => {
  let release
  audios[0].playImpl = () => new Promise((resolve) => { release = resolve })
  player.playList([song('a'), song('b')])
  await flush()
  audios[0].playImpl = undefined
  player.play(song('b'))
  await flush()
  release()
  await flush()
  assert.deepEqual(history, ['b'])
  assert.equal(player.current.id, 'b')
})

test('浏览器自动播放限制不触发换源或跳歌', async () => {
  let calls = 0
  api.resolve = async (current) => { calls++; return result(current) }
  for (const audio of audios) audio.playImpl = () => Promise.reject(new DOMException('requires gesture', 'NotAllowedError'))
  player.playList([song('a'), song('b')])
  await flush()
  assert.equal(player.current.id, 'a')
  assert.equal(player.loading, false)
  assert.equal(calls, 1)
})

test('解析期间暂停后请求失败，不自动播放下一首', async () => {
  let rejectResolve
  let calls = 0
  api.resolve = (current) => {
    calls++
    if (current.id === 'a') return new Promise((_, reject) => { rejectResolve = reject })
    return Promise.resolve(result(current))
  }
  player.playList([song('a'), song('b')])
  await flush()
  player.toggle()
  rejectResolve(new Error('temporary network failure'))
  await flush()
  assert.equal(player.current.id, 'a')
  assert.equal(player.playing, false)
  assert.equal(player.loading, false)
  assert.equal(calls, 1)
  assert.equal(audios.reduce((sum, audio) => sum + audio.playCalls, 0), 0)
})

test('缓冲期间暂停引起的 AbortError 不触发换源', async () => {
  let calls = 0
  api.resolve = async (current) => { calls++; return result(current) }
  const audio = audios[0]
  audio.playImpl = () => new Promise((_, reject) => { audio.pendingPlayReject = reject })
  player.playList([song('a')])
  await flush()
  assert.equal(player.loading, true)
  player.toggle()
  await flush()
  assert.equal(player.current.id, 'a')
  assert.equal(player.resolved.song.id, 'a')
  assert.equal(player.playing, false)
  assert.equal(player.loading, false)
  assert.equal(calls, 1)
})

test('快速暂停继续时，旧 play 的异常不能覆盖新的播放意图', async () => {
  let calls = 0
  api.resolve = async (current) => { calls++; return result(current) }
  const audio = audios[0]
  audio.playImpl = () => new Promise((_, reject) => { audio.pendingPlayReject = reject })
  player.playList([song('a')])
  await flush()
  player.toggle()
  audio.playImpl = undefined
  player.toggle()
  await flush()
  assert.equal(player.playing, true)
  assert.equal(player.resolved.song.id, 'a')
  assert.equal(calls, 1)
  audio.dispatchEvent(new Event('waiting'))
  assert.equal(player.loading, true, '继续播放后仍应处理缓冲事件')
  audio.dispatchEvent(new Event('playing'))
})

test('最终失败停止后，播放键会重新解析并恢复播放', async () => {
  let calls = 0
  api.resolve = async (original) => {
    calls++
    return { ...result({ ...original, source: 'qq', id: `attempt-${calls}` }), switched: true }
  }
  player.playList([song('original')])
  await flush()
  audios.find((audio) => !audio.paused).dispatchEvent(new Event('error'))
  await flush()
  audios.find((audio) => !audio.paused).dispatchEvent(new Event('error'))
  await flush()
  assert.equal(player.resolved, null)
  assert.equal(player.playing, false)
  player.toggle()
  await flush()
  assert.equal(calls, 3)
  assert.equal(player.current.id, 'original')
  assert.equal(player.resolved.song.id, 'attempt-3')
  assert.equal(player.playing, true)
})

test('播放中换源成功后从原位置继续', async () => {
  api.resolve = async (original, _, failed) => ({
    ...result({ ...original, source: 'qq', id: failed ? 'recovered' : 'initial' }), switched: true,
  })
  player.playList([song('original')])
  await flush()
  const active = audios.find((audio) => !audio.paused)
  active.currentTime = 72.5
  active.dispatchEvent(new Event('timeupdate'))
  active.dispatchEvent(new Event('error'))
  await flush()
  assert.equal(player.resolved.song.id, 'recovered')
  assert.equal(player.currentTime, 72.5)
  assert.equal(audios.find((audio) => !audio.paused).currentTime, 72.5)
  assert.equal(player.playing, true)
})

test('列表到位就预热首曲，点击播放复用解析和备用元素且预热不自动播放', async () => {
  const calls = []
  api.resolve = async (current) => { calls.push(current.id); return result(current) }
  const songs = [song('a'), song('b')]
  player.prepareList(songs)
  await flush()
  const warmed = audios.find((audio) => audio.src)
  assert.ok(warmed)
  assert.deepEqual(calls, ['a'])
  assert.equal(player.started, false)
  assert.equal(player.playing, false)
  assert.equal(player.index, -1)
  assert.deepEqual(player.queue, [])
  assert.equal(audios.reduce((sum, audio) => sum + audio.playCalls, 0), 0)

  player.playList(songs)
  await flush()
  assert.equal(warmed.paused, false, '首曲直接采用预缓冲元素')
  assert.equal(calls.filter((id) => id === 'a').length, 1)
  assert.equal(player.current.id, 'a')
})

test('新的首曲预热取消旧解析，旧结果和旧清理函数不能覆盖新缓冲', async () => {
  let release, oldSignal
  api.resolve = async (current, signal) => {
    if (current.id === 'a') {
      oldSignal = signal
      return new Promise((resolve) => { release = () => resolve(result(current)) })
    }
    return result(current)
  }
  const stopOld = player.prepareList([song('a')])
  await flush()
  const stopNew = player.prepareList([song('b')])
  await flush()
  assert.equal(oldSignal.aborted, true)
  stopOld()
  release()
  await flush()
  assert.equal(new URL(audios.find((audio) => audio.src).src, 'http://localhost').searchParams.get('id'), 'b')
  assert.equal(audios.reduce((sum, audio) => sum + audio.playCalls, 0), 0)
  stopNew()
  assert.equal(audios.some((audio) => audio.src), false)
})

test('实际首曲起播前不解析下一首，切换到其它首曲会停止旧缓冲', async () => {
  const calls = []
  let release, finishPlay
  api.resolve = async (current) => {
    calls.push(current.id)
    if (current.id === 'b') return new Promise((resolve) => { release = () => resolve(result(current)) })
    return result(current)
  }
  player.prepareList([song('a')])
  await flush()
  player.playList([song('b'), song('c')])
  assert.equal(audios.some((audio) => audio.src), false, '首曲解析期间应停止其它歌曲下载')
  audios[0].playImpl = () => new Promise((resolve) => { finishPlay = resolve })
  release()
  await flush()
  assert.deepEqual(calls, ['a', 'b'])
  assert.equal(player.loading, true)
  audios[0].dispatchEvent(new Event('playing'))
  finishPlay()
  await flush()
  assert.deepEqual(calls, ['a', 'b', 'c'])
})

test('首曲只有试听时继续预热完整候选，实际播放直接跳过不可用歌曲', async () => {
  const calls = []
  api.resolve = async (current) => {
    calls.push(current.id)
    return { ...result(current), preview: current.id === 'a' }
  }
  const songs = [song('a'), song('b')]
  player.prepareList(songs)
  player.prepare(songs[0], true)
  await flush()
  const warmed = audios.find((audio) => audio.src)
  assert.equal(new URL(warmed.src, 'http://localhost').searchParams.get('id'), 'b')
  assert.deepEqual(calls, ['a', 'a', 'b'])
  assert.equal(player.started, false)
  player.playList(songs)
  await flush()
  assert.equal(player.current.id, 'b')
  assert.equal(warmed.paused, false)
  assert.deepEqual(calls, ['a', 'a', 'b'], '不应重复解析刚确认不可用的首曲')
})

test('下一首只有试听时缓冲后面的完整歌曲，切歌复用已准备结果', async () => {
  const calls = []
  api.resolve = async (current) => {
    calls.push(current.id)
    return { ...result(current), preview: current.id === 'b' }
  }
  player.playList([song('a'), song('b'), song('c')])
  await flush()
  const warmed = audios.find((audio) => audio.paused && audio.src)
  assert.equal(new URL(warmed.src, 'http://localhost').searchParams.get('id'), 'c')
  assert.deepEqual(calls, ['a', 'b', 'b', 'c'])
  player.next()
  await flush()
  assert.equal(player.current.id, 'c')
  assert.equal(warmed.paused, false)
  assert.equal(calls.filter((id) => id === 'b').length, 2)
  assert.equal(calls.filter((id) => id === 'c').length, 1)
})

test('恢复的队列自动预热当前曲目，保留队列和暂停状态', async () => {
  player.$dispose()
  storage.set('kaishui.player', JSON.stringify({ queue: [song('a'), song('b')], index: 1 }))
  audios = []
  const calls = []
  api.resolve = async (current) => { calls.push(current.id); return result(current) }
  setActivePinia(createPinia())
  player = usePlayer()
  await flush()
  const warmed = audios.find((audio) => audio.src)
  assert.equal(new URL(warmed.src, 'http://localhost').searchParams.get('id'), 'b')
  assert.deepEqual(calls, ['b'])
  assert.equal(player.current.id, 'b')
  assert.equal(player.started, false)
  assert.equal(audios.reduce((sum, audio) => sum + audio.playCalls, 0), 0)
  player.toggle()
  await flush()
  assert.equal(warmed.paused, false)
  assert.equal(calls.filter((id) => id === 'b').length, 1)
})

test('推荐列表出现后自动预热，离开页面取消后台缓冲且再次进入命中缓存', async () => {
  let calls = 0
  api.resolve = async (current) => { calls++; return result(current) }
  player.feedPreview = [song('a'), song('b')]
  player.previewActive = true
  await flush()
  assert.equal(new URL(audios.find((audio) => audio.src).src, 'http://localhost').searchParams.get('id'), 'a')
  assert.equal(player.started, false)
  assert.deepEqual(player.queue, [])
  assert.equal(audios.reduce((sum, audio) => sum + audio.playCalls, 0), 0)
  player.previewActive = false
  await flush()
  assert.equal(audios.some((audio) => audio.src), false)
  player.previewActive = true
  await flush()
  assert.equal(calls, 1)
  assert.equal(audios.some((audio) => audio.src), true)
})

test('全部没有完整音源时停止，显式播放键允许重新解析', async () => {
  let calls = 0
  api.resolve = async (current) => { calls++; return { ...result(current), preview: true } }
  player.playList([song('a'), song('b')])
  await flush()
  assert.equal(player.playing, false)
  assert.equal(player.loading, false)
  assert.equal(player.resolved, null)
  assert.equal(audios.some((audio) => audio.src), false)
  assert.equal(audios.reduce((sum, audio) => sum + audio.playCalls, 0), 0)
  assert.equal(calls, 4)
  const failed = player.current.id
  api.resolve = async (current) => { calls++; return result(current) }
  player.toggle()
  await flush()
  assert.equal(player.current.id, failed)
  assert.equal(player.playing, true)
  assert.equal(calls, 5)
})

test('单曲预热扩展为完整列表时复用当前请求，失败后继续后续候选', async () => {
  let release
  const calls = []
  api.resolve = async (current, _, failed) => {
    calls.push(current.id)
    if (current.id === 'a' && !failed) return new Promise((resolve) => {
      release = () => resolve({ ...result(current), preview: true })
    })
    return { ...result(current), preview: current.id === 'a' }
  }
  player.prepare(song('a'), true)
  await flush()
  player.prepareList([song('a'), song('b')])
  release()
  await flush()
  assert.deepEqual(calls, ['a', 'a', 'b'])
  assert.equal(new URL(audios.find((audio) => audio.src).src, 'http://localhost').searchParams.get('id'), 'b')
})

test('离开推荐页后，新页面首曲预热不会被旧队列抢占', async () => {
  player.queue = [song('old')]
  player.index = 0
  player.feedPreview = [song('feed')]
  player.previewActive = true
  await flush()
  player.previewActive = false
  player.prepareList([song('new')])
  await flush()
  assert.equal(new URL(audios.find((audio) => audio.src).src, 'http://localhost').searchParams.get('id'), 'new')
  assert.equal(player.current.id, 'old', '预热不替换旧队列')
})

test('连续慢失败超过负缓存时长时，一轮下一首预取仍只尝试每首一次', async () => {
  const calls = []
  const originalNow = Date.now
  let now = originalNow()
  Date.now = () => now
  api.resolve = async (current) => {
    calls.push(current.id)
    if (current.id === 'b') throw new Error('unavailable')
    if (current.id === 'c') { now += 16_000; throw new Error('unavailable') }
    return result(current)
  }
  try {
    player.playList([song('a'), song('b'), song('c'), song('d')])
    await flush()
    assert.deepEqual(calls, ['a', 'b', 'c', 'd'])
    const warmed = audios.find((audio) => audio.paused && audio.src)
    assert.equal(new URL(warmed.src, 'http://localhost').searchParams.get('id'), 'd')
    player.next()
    await flush()
    assert.equal(player.current.id, 'd', '实际下一首应沿用成功准备的完整候选')
    assert.equal(warmed.paused, false)
  } finally { Date.now = originalNow }
})

test('预缓冲实际只有 60 秒时不播放并跳过，继续准备完整候选', async () => {
  const songs = [song('a'), song('b')].map((current) => ({ ...current, duration: 215 }))
  for (const audio of audios) audio.duration = 215
  const calls = []
  api.resolve = async (current) => { calls.push(current.id); return result(current) }
  const stop = player.prepareList(songs)
  await flush()
  const warmed = audios.find((audio) => audio.src)
  warmed.duration = 60
  warmed.dispatchEvent(new Event('loadedmetadata'))
  await flush()
  assert.equal(new URL(warmed.src, 'http://localhost').searchParams.get('id'), 'b')
  assert.deepEqual(calls, ['a', 'b'])
  assert.equal(audios.reduce((sum, audio) => sum + audio.playCalls, 0), 0)
  warmed.duration = 215
  warmed.dispatchEvent(new Event('loadedmetadata'))
  player.playList(songs)
  await flush()
  assert.equal(player.current.id, 'b')
  assert.equal(warmed.paused, false)
  stop()
  assert.equal(warmed.paused, false, '旧预热清理不能暂停已开始的完整歌曲')
})

test('active 元素在 play 前拦截隐藏试听，按失败候选重新找源', async () => {
  const calls = []
  audios[0].duration = 60
  api.resolve = async (original, _, failed) => {
    calls.push(failed?.id)
    if (failed) audios[0].duration = 215
    return { ...result({ ...original, source: 'qq', id: failed ? 'full' : 'fragment' }), switched: true }
  }
  player.playList([{ ...song('original'), duration: 215 }])
  await flush()
  assert.deepEqual(calls, [undefined, 'fragment'])
  assert.equal(player.resolved.song.id, 'full')
  assert.equal(player.playing, true)
  assert.equal(audios.reduce((sum, audio) => sum + audio.playCalls, 0), 1, '隐藏试听不应调用 play')
})

test('active 元素延迟到达的 loadedmetadata 揭示隐藏试听时，暂停并换源', async () => {
  const active = audios[0]
  active.readyState = 0
  active.duration = NaN
  active.playImpl = () => new Promise((_, reject) => { active.pendingPlayReject = reject })
  const calls = []
  api.resolve = async (original, _, failed) => {
    calls.push(failed?.id)
    if (failed) {
      active.playImpl = undefined
      active.duration = 215
    }
    return { ...result({ ...original, source: 'qq', id: failed ? 'full' : 'fragment' }), switched: true }
  }
  player.playList([{ ...song('original'), duration: 215 }])
  await flush()
  active.readyState = 1
  active.duration = 60
  active.dispatchEvent(new Event('loadedmetadata'))
  await flush()
  assert.deepEqual(calls, [undefined, 'fragment'])
  assert.equal(player.resolved.song.id, 'full')
  assert.equal(player.playing, true)
  assert.deepEqual(history, ['original'])
})

test('真实短曲、约 10% 时长误差和本地文件不会被完整性校验误伤', async () => {
  const cases = [
    { expected: 45, actual: 40, source: 'soda' },
    { expected: 215, actual: 195, source: 'soda' },
    { expected: 215, actual: 60, source: 'localfile' },
  ]
  let calls = 0
  api.resolve = async (current) => { calls++; return result(current) }
  for (const [i, fixture] of cases.entries()) {
    for (const audio of audios) audio.duration = fixture.actual
    player.playList([{ ...song(`case-${i}`), duration: fixture.expected, source: fixture.source }])
    await flush()
    assert.equal(player.playing, true, `应放行 ${JSON.stringify(fixture)}`)
    assert.equal(player.resolved.preview, false)
  }
  assert.equal(calls, 2, '本地文件无需远程解析')
})

test('恢复队列的旧歌词迟到时不重新解析已取消的曲目', async () => {
  player.$dispose()
  storage.set('kaishui.player', JSON.stringify({ queue: [song('old')], index: 0 }))
  audios = []
  const calls = []
  let releaseLyric, releaseNew, newSignal
  api.lyric = () => new Promise((resolve) => { releaseLyric = () => resolve({ lyric: '' }) })
  api.resolve = (current, signal) => {
    calls.push(current.id)
    return new Promise((resolve, reject) => {
      signal.addEventListener('abort', () => reject(new DOMException('canceled', 'AbortError')), { once: true })
      if (current.id === 'new') {
        newSignal = signal
        releaseNew = () => resolve(result(current))
      }
    })
  }
  setActivePinia(createPinia())
  player = usePlayer()
  await flush()
  player.prepareList([song('new')])
  await flush()
  releaseLyric()
  await flush()
  assert.deepEqual(calls, ['old', 'new'], '歌词兜底不能重启已被新列表取消的旧解析')
  assert.equal(newSignal.aborted, false)
  releaseNew()
  await flush()
  assert.equal(new URL(audios.find((audio) => audio.src).src, 'http://localhost').searchParams.get('id'), 'new')
  assert.equal(player.current.id, 'old', '预热不替换恢复的队列')
  assert.equal(player.playing, false)
})

test('同首曲的新列表接管预热后，旧列表清理不能取消共享解析', async () => {
  let release, signal
  let calls = 0
  api.resolve = (current, currentSignal) => {
    calls++
    signal = currentSignal
    return new Promise((resolve) => { release = () => resolve(result(current)) })
  }
  const stopOld = player.prepareList([song('a')])
  await flush()
  const stopNew = player.prepareList([song('a'), song('b')])
  stopOld()
  assert.equal(signal.aborted, false, '新列表仍需共享请求，旧清理不得取消它')
  release()
  await flush()
  assert.equal(calls, 1)
  assert.equal(new URL(audios.find((audio) => audio.src).src, 'http://localhost').searchParams.get('id'), 'a')
  stopNew()
  assert.equal(audios.some((audio) => audio.src), false)
})

test('推荐页的兼容单曲预热不会接管列表的清理所有权', async () => {
  const stop = player.prepareList([song('a'), song('b')])
  await flush()
  player.prepare(song('a'), true)
  stop()
  assert.equal(audios.some((audio) => audio.src), false, '离开页面仍应停止备用音频缓冲')
  assert.equal(player.started, false)
  assert.equal(audios.reduce((sum, audio) => sum + audio.playCalls, 0), 0)
})

test('换源歌词只复用当前播放解析，切歌后不请求旧候选的歌词', async () => {
  let releaseOld, resolves = 0
  const lyricCalls = []
  api.resolve = (current) => {
    resolves++
    if (current.id === 'old') return new Promise((resolve) => {
      releaseOld = () => resolve({ ...result({ ...current, id: 'old-switched', source: 'qq' }), switched: true })
    })
    return Promise.resolve({ ...result({ ...current, id: 'new-switched', source: 'qq' }), switched: true })
  }
  api.lyric = async (current) => {
    lyricCalls.push(current.id)
    return { lyric: current.source === 'qq' ? '[00:00.00]full lyric' : '' }
  }
  player.playList([song('old')])
  await flush()
  player.playList([song('new')])
  await flush()
  releaseOld()
  await flush()
  assert.equal(resolves, 2, '歌词获取不应发起独立的播放解析')
  assert.deepEqual(lyricCalls, ['old', 'new', 'new-switched'])
  assert.equal(player.current.id, 'new')
  assert.equal(player.playing, true)
  assert.equal(player.lyrics[0].text, 'full lyric')
})

test('上一首沿已听历史返回，跳过的预取候选即使恢复可用也不插入历史', async () => {
  const originalNow = Date.now
  let now = originalNow(), bAvailable = false
  const calls = []
  Date.now = () => now
  api.resolve = async (current) => {
    calls.push(current.id)
    if (current.id === 'b' && !bAvailable) throw new Error('没有完整音源')
    return result(current)
  }
  try {
    player.playList([song('a'), song('b'), song('c')])
    await flush()
    player.next()
    await flush()
    assert.equal(player.current.id, 'c')
    now += 16_000
    bAvailable = true
    player.prev()
    await flush()
    assert.equal(player.current.id, 'a', '上一首是实际听过的 a，不是队列中未起播的 b')
    assert.equal(calls.filter((id) => id === 'b').length, 1)
    player.next()
    await flush()
    assert.equal(player.current.id, 'c', '回退后的下一首沿已听历史前进')
  } finally { Date.now = originalNow }
})

test('上一首尚未知的解析失败会继续向前找，不能反向回到刚才的歌曲', async () => {
  const calls = []
  api.resolve = async (current) => {
    calls.push(current.id)
    if (current.id === 'b') throw new Error('没有完整音源')
    return result(current)
  }
  player.playList([song('a'), song('b'), song('c')], 2)
  await flush()
  player.prev()
  await flush()
  assert.equal(player.current.id, 'a')
  assert.equal(player.playing, true)
  assert.equal(calls.filter((id) => id === 'b').length, 1)
})

test('随机模式上一首和下一首沿真实播放轨迹回退和前进', async () => {
  const originalRandom = Math.random
  Math.random = () => 0.99
  player.mode = 'shuffle'
  try {
    player.playList([song('a'), song('b'), song('c'), song('d')])
    await flush()
    player.next()
    await flush()
    assert.equal(player.current.id, 'd')
    player.next()
    await flush()
    assert.equal(player.current.id, 'c')
    player.prev()
    await flush()
    assert.equal(player.current.id, 'd')
    player.prev()
    await flush()
    assert.equal(player.current.id, 'a')
    player.next()
    await flush()
    assert.equal(player.current.id, 'd')
  } finally { Math.random = originalRandom }
})

test('快速切过仍在解析的曲目不进入已听历史，取消也不记成歌曲不可用', async () => {
  let bCalls = 0
  api.resolve = (current, signal) => {
    if (current.id === 'b' && ++bCalls === 1) return new Promise((_, reject) => {
      signal.addEventListener('abort', () => reject(new DOMException('切歌取消', 'AbortError')), { once: true })
    })
    return Promise.resolve(result(current))
  }
  player.playList([song('a'), song('b'), song('c')])
  await flush()
  player.next()
  player.next()
  await flush()
  assert.equal(player.current.id, 'c')
  player.prev()
  await flush()
  assert.equal(player.current.id, 'a', 'b 尚未起播，上一首应回到 a')
  assert.equal(bCalls, 1)
  player.play(song('b'))
  await flush()
  assert.equal(player.current.id, 'b')
  assert.equal(player.playing, true)
  assert.equal(bCalls, 2, '用户明确播放已取消的曲目时可以重新解析')
})

test('已听歌曲预取临时失败后，上一首仍可立即重试，不被失败缓存挡住', async () => {
  const originalNow = Date.now
  let now = originalNow(), aCalls = 0
  Date.now = () => now
  api.resolve = async (current) => {
    if (current.id === 'a' && ++aCalls === 2) throw Object.assign(new Error('音源暂时超时'), { retryable: true })
    return result(current)
  }
  try {
    player.playList([song('a'), song('b')])
    await flush()
    now += 181_000
    player.next()
    await flush()
    assert.equal(player.current.id, 'b')
    assert.equal(aCalls, 2, '回到 a 的预取遇到一次临时故障')
    player.prev()
    await flush()
    assert.equal(player.current.id, 'a')
    assert.equal(player.playing, true)
    assert.equal(aCalls, 3, '明确回到已听歌曲时立即重新解析')
  } finally { Date.now = originalNow }
})

test('上一首取流连续失败时只换一次源，然后保持回退方向寻找完整歌曲', async () => {
  const bSources = []
  api.resolve = async (current, _, failed) => {
    if (current.id !== 'b') return result(current)
    bSources.push(failed?.id)
    return { ...result({ ...current, source: 'qq', id: failed ? 'b-retry' : 'b-initial' }), switched: true }
  }
  for (const audio of audios) audio.playImpl = () => {
    const id = new URL(audio.src, 'http://localhost').searchParams.get('id')
    if (id?.startsWith('b-')) return Promise.reject(new Error('取流失败'))
    audio.dispatchEvent(new Event('playing'))
    return Promise.resolve()
  }
  player.playList([song('a'), song('b'), song('c')], 2)
  await flush()
  player.prev()
  await flush()
  assert.equal(player.current.id, 'a')
  assert.equal(player.playing, true)
  assert.deepEqual(bSources, [undefined, 'b-initial'])
})

test('临时故障不留负缓存时，每轮自动查找仍有边界，显式重试有独立次数预算', async () => {
  const calls = []
  api.resolve = async (current) => {
    calls.push(current.id)
    throw Object.assign(new Error('上游暂时不可用'), { retryable: true })
  }
  player.playList([song('a'), song('b'), song('c')])
  await flush()
  assert.equal(player.playing, false)
  assert.equal(player.loading, false)
  assert.deepEqual(calls, ['a', 'b', 'c'])
  player.toggle()
  await flush()
  assert.equal(player.playing, false)
  assert.equal(player.loading, false)
  assert.deepEqual(calls, ['a', 'b', 'c', 'c', 'a', 'b'])
  assert.equal(audios.some((audio) => audio.src), false)
})

test('已播超过五秒的上一首先回开头，再次点击才回到上一首历史', async () => {
  player.playList([song('a'), song('b'), song('c')])
  await flush()
  player.next()
  await flush()
  const active = audios.find((audio) => !audio.paused)
  active.currentTime = 12
  active.dispatchEvent(new Event('timeupdate'))
  player.prev()
  await flush()
  assert.equal(player.current.id, 'b')
  assert.equal(active.currentTime, 0)
  assert.equal(player.currentTime, 0)
  player.prev()
  await flush()
  assert.equal(player.current.id, 'a')
})

test('回退后显式下一首播放优先于原来的前向历史，新增和移动队列歌曲都生效', async () => {
  for (const id of ['d', 'b']) {
    player.playList([song('a'), song('b'), song('c')])
    await flush()
    player.play(song('c'))
    await flush()
    player.prev()
    await flush()
    assert.equal(player.current.id, 'a')
    player.insertNext(song(id), false)
    await flush()
    const warmed = audios.find((audio) => audio.paused && audio.src)
    assert.equal(new URL(warmed.src, 'http://localhost').searchParams.get('id'), id)
    player.next()
    await flush()
    assert.equal(player.current.id, id, '显式插入的下一首不能被前向历史 c 覆盖')
    assert.equal(warmed.paused, false, '预取只准备音频，不能提前消费显式插入优先级')
    player.prev()
    await flush()
    assert.equal(player.current.id, 'a', '插入下一首仍保留之前真正听过的回退历史')
  }
})

test('回退后手动播放已有队列歌曲会建立新分支，随后可沿新分支前进后退', async () => {
  player.playList([song('a'), song('b'), song('c')])
  await flush()
  player.play(song('c'))
  await flush()
  player.prev()
  await flush()
  player.play(song('b'))
  await flush()
  player.prev()
  await flush()
  assert.equal(player.current.id, 'a')
  player.next()
  await flush()
  assert.equal(player.current.id, 'b')
})

test('回退后移除前向历史中的歌曲，下一首会跳过已移除条目', async () => {
  player.playList([song('a'), song('b'), song('c')])
  await flush()
  player.play(song('c'))
  await flush()
  player.prev()
  await flush()
  player.removeAt(player.queue.findIndex((current) => current.id === 'c'))
  await flush()
  player.next()
  await flush()
  assert.equal(player.current.id, 'b')
  player.prev()
  await flush()
  assert.equal(player.current.id, 'a')
})

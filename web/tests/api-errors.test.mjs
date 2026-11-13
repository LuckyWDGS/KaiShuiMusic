import { after, before, test } from 'node:test'
import assert from 'node:assert/strict'
import { createServer } from 'vite'

let server, api, SongResolutionCache
const originalFetch = globalThis.fetch
const song = { id:'a', source:'soda', name:'测试', artist:'原唱' }
const resolved = { song, preview:false, switched:false }
const response = (body) => new Response(JSON.stringify(body), { headers:{'Content-Type':'application/json'} })
before(async () => {
  server = await createServer({ server: { middlewareMode:true, hmr:false, ws:false, watch:null }, appType:'custom' })
  ;({ api } = await server.ssrLoadModule('/src/api/index.ts'))
  ;({ SongResolutionCache } = await server.ssrLoadModule('/src/utils/resolveCache.ts'))
})
after(async () => { globalThis.fetch = originalFetch; await server.close() })

test('解析API保留临时失败标记，确证无全曲不标为可重试故障', async () => {
  for (const [status, body, retryable] of [
    [503, { error:'音源暂时超时', retryable:true }, true],
    [429, { error:'请求频率受限' }, true],
    [502, { error:'暂未找到可播放的完整音源' }, false],
  ]) {
    globalThis.fetch = async () => new Response(JSON.stringify(body), { status, headers:{'Content-Type':'application/json'} })
    await assert.rejects(api.resolve({id:'a',source:'soda'}), error =>
      error.status === status && error.retryable === retryable && error.message === body.error)
  }
})

test('本地服务连接失败可重试，用户取消仍保持AbortError', async () => {
  globalThis.fetch = async () => { throw new TypeError('fetch failed') }
  await assert.rejects(api.resolve({id:'a',source:'soda'}), error => error.retryable && error.status === 0)
  const canceled = new DOMException('canceled','AbortError')
  globalThis.fetch = async () => { throw canceled }
  await assert.rejects(api.resolve({id:'a',source:'soda'}), error => error === canceled)
})

test('成功响应正文中断或非法 JSON 后立即重试，不缓存成成功或歌曲不可用', async () => {
  for (const broken of [
    () => new Response(new ReadableStream({ start(controller) { controller.error(new TypeError('body interrupted')) } })),
    () => new Response('{"song":'),
  ]) {
    let calls = 0
    globalThis.fetch = async () => ++calls === 1 ? broken() : response(resolved)
    const cache = new SongResolutionCache((song, signal) => api.resolve(song, signal))
    try {
      await assert.rejects(cache.get(song), error => error.retryable === true && error.status === 200)
      assert.equal(cache.isUnavailable(song), false)
      assert.deepEqual(await cache.get(song), resolved)
      assert.equal(calls, 2, '正文失败必须允许下一次请求重试')
      await cache.get(song)
      assert.equal(calls, 2, '正常结果仍可复用')
    } finally { cache.clear() }
  }
})

test('解析成功响应缺少必要结构时可重试，不污染缓存', async () => {
  for (const malformed of [
    null, [], {}, { ...resolved, song:null },
    { ...resolved, song:{ source:'soda' } }, { ...resolved, song:{ id:'a' } },
    { ...resolved, song:{ id:1, source:'soda' } }, { ...resolved, song:{ id:'a', source:'  ' } },
    { ...resolved, preview:'false' }, { ...resolved, switched:undefined },
    { ...resolved, expires_at:'soon' },
  ]) {
    let calls = 0
    globalThis.fetch = async () => response(++calls === 1 ? malformed : resolved)
    const cache = new SongResolutionCache((song, signal) => api.resolve(song, signal))
    try {
      await assert.rejects(cache.get(song), error => error.retryable === true)
      assert.equal(cache.isUnavailable(song), false)
      assert.deepEqual(await cache.get(song), resolved)
      assert.equal(calls, 2)
    } finally { cache.clear() }
  }
})

test('正文读取取消保留 AbortError，取消结果不占用解析缓存', async () => {
  const canceled = new DOMException('body canceled','AbortError')
  let calls = 0
  globalThis.fetch = async () => ++calls === 1
    ? { ok:true, status:200, json:async () => { throw canceled } }
    : response(resolved)
  const cache = new SongResolutionCache((song, signal) => api.resolve(song, signal))
  try {
    await assert.rejects(cache.get(song), error => error === canceled)
    assert.equal(cache.isUnavailable(song), false)
    assert.deepEqual(await cache.get(song), resolved)
    assert.equal(calls, 2)
  } finally { cache.clear() }
})

test('合法解析结果的预取与播放共享请求，旧服务端试听仍只重试一次', async () => {
  const previewSong = { ...song, id:'preview', source:'qq' }
  const requests = []
  let finish
  globalThis.fetch = async (_, init) => {
    requests.push(JSON.parse(init.body))
    if (requests.length === 1) return new Promise(resolve => { finish = resolve })
    return response(resolved)
  }
  const cache = new SongResolutionCache((song, signal, failed) => api.resolve(song, signal, failed))
  try {
    const prefetch = cache.get(song)
    const playback = cache.get(song)
    assert.equal(prefetch, playback)
    finish(response({ song:previewSong, preview:true, switched:true }))
    assert.deepEqual(await playback, resolved)
    assert.deepEqual(requests[1].failed, previewSong)
    await cache.get(song)
    assert.equal(requests.length, 2)
  } finally { cache.clear() }
})

test('错误响应正文为空对象以外的 JSON 时仍保留 HTTP 故障语义', async () => {
  globalThis.fetch = async () => new Response('null', { status:503 })
  await assert.rejects(api.resolve(song), error => error.status === 503 && error.retryable === true)
})

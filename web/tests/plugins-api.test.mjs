import { after, afterEach, before, test } from 'node:test'
import assert from 'node:assert/strict'
import { createServer } from 'vite'

let server, api
const originalFetch = globalThis.fetch
const json = (body, status = 200) => new Response(JSON.stringify(body), { status, headers:{'Content-Type':'application/json'} })
const status = (extra = {}) => ({
  id:'plugin-demo', name:'演示', version:'1.0.0', enabled:true, capabilities:['search', 'stream'], installed_at:1764633600, ...extra,
})

/** 记录请求并返回固定响应 */
function mockFetch(respond) {
  const calls = []
  globalThis.fetch = async (url, init = {}) => {
    calls.push({ url, method: init.method || 'GET', headers: init.headers, body: init.body === undefined ? undefined : JSON.parse(init.body) })
    return respond(url, init)
  }
  return calls
}

before(async () => {
  server = await createServer({ server: { middlewareMode:true, hmr:false, ws:false, watch:null }, appType:'custom' })
  ;({ api } = await server.ssrLoadModule('/src/api/index.ts'))
})
afterEach(() => { globalThis.fetch = originalFetch })
after(async () => { globalThis.fetch = originalFetch; await server.close() })

test('插件列表：GET /api/plugins，Go 的 null 切片规整为空数组', async () => {
  const calls = mockFetch(() => json({ plugins:[status(), status({ id:'plugin-b', name:'乙', capabilities:null, enabled:false })] }))
  const { plugins } = await api.plugins()
  assert.deepEqual(calls, [{ url:'/api/plugins', method:'GET', headers:undefined, body:undefined }])
  assert.equal(plugins.length, 2)
  assert.deepEqual(plugins[0], status())
  assert.deepEqual(plugins[1].capabilities, [])
  assert.equal(plugins[1].enabled, false)

  mockFetch(() => json({ plugins:null }))
  assert.deepEqual(await api.plugins(), { plugins:[] })
})

test('插件列表：丢弃缺少 ID 的条目和未知能力，缺少名称时用 ID', async () => {
  mockFetch(() => json({ plugins:[
    null, 'x', { name:'无 ID' }, { id:'' },
    { id:'plugin-c', name:'  ', capabilities:['search', 'download', 1, 'lyric'], installed_at:'soon' },
  ] }))
  const { plugins } = await api.plugins()
  assert.equal(plugins.length, 1)
  assert.equal(plugins[0].name, 'plugin-c')
  assert.deepEqual(plugins[0].capabilities, ['search', 'lyric'])
  assert.equal(plugins[0].installed_at, 0)
})

test('安装插件：源码和地址二选一，只发送对应字段', async () => {
  const calls = mockFetch(() => json(status()))
  assert.deepEqual(await api.installPlugin({ code:'module.exports = { platform: "演示" }' }), status())
  await api.installPlugin({ url:'https://example.com/plugin.js' })
  await api.installPlugin({ url:'https://example.com/a.js', code:undefined, extra:'x' })
  assert.deepEqual(calls.map(({ url, method, body }) => ({ url, method, body })), [
    { url:'/api/plugins', method:'POST', body:{ code:'module.exports = { platform: "演示" }' } },
    { url:'/api/plugins', method:'POST', body:{ url:'https://example.com/plugin.js' } },
    { url:'/api/plugins', method:'POST', body:{ url:'https://example.com/a.js' } },
  ])
  assert.equal(calls[0].headers['Content-Type'], 'application/json')
})

test('非本机操作被拒绝时显示服务端给出的原因', async () => {
  const message = '插件只能在运行开水音乐的电脑上管理'
  mockFetch(() => json({ error:message }, 403))
  for (const call of [
    () => api.installPlugin({ url:'https://example.com/plugin.js' }),
    () => api.removePlugin('plugin-demo'),
    () => api.setPluginEnabled('plugin-demo', true),
  ]) {
    await assert.rejects(call(), (error) =>
      error.name === 'ApiError' && error.status === 403 && error.message === message && error.retryable === false)
  }
  mockFetch(() => json({}, 403))
  await assert.rejects(api.installPlugin({ code:'x' }), (error) => error.status === 403 && error.message === '请求失败 (403)')
})

test('删除插件：DELETE /api/plugins/{id}，ID 经过编码，返回剩余列表', async () => {
  const calls = mockFetch(() => json({ plugins:[status({ id:'plugin-b' })] }))
  const { plugins } = await api.removePlugin('plugin-a/../b?x=1')
  assert.deepEqual(calls.map(({ url, method, body }) => ({ url, method, body })), [
    { url:'/api/plugins/plugin-a%2F..%2Fb%3Fx%3D1', method:'DELETE', body:undefined },
  ])
  assert.deepEqual(plugins.map((p) => p.id), ['plugin-b'])
})

test('启停插件：POST /api/plugins/{id}/enabled，返回最新状态', async () => {
  const calls = mockFetch((_, init) => json(status({ enabled:JSON.parse(init.body).enabled })))
  assert.equal((await api.setPluginEnabled('plugin-demo', false)).enabled, false)
  assert.equal((await api.setPluginEnabled('plugin #2', true)).enabled, true)
  assert.deepEqual(calls.map(({ url, method, body }) => ({ url, method, body })), [
    { url:'/api/plugins/plugin-demo/enabled', method:'POST', body:{ enabled:false } },
    { url:'/api/plugins/plugin%20%232/enabled', method:'POST', body:{ enabled:true } },
  ])
})

test('安装或启停成功但响应结构异常时报错，不返回残缺状态', async () => {
  for (const body of [null, [], {}, { id:'' }, { name:'缺 ID' }]) {
    mockFetch(() => json(body))
    await assert.rejects(api.installPlugin({ code:'x' }), (error) => error.name === 'ApiError' && error.status === 200)
    await assert.rejects(api.setPluginEnabled('plugin-demo', true), (error) => error.name === 'ApiError')
  }
})

test('来源列表包含插件名称', async () => {
  const calls = mockFetch(() => json({ song:[], playlist:[], album:[], toplist:[], all:[], plugins:[{ id:'plugin-demo', name:'演示' }] }))
  const sources = await api.sources()
  assert.equal(calls[0].url, '/api/sources')
  assert.deepEqual(sources.plugins, [{ id:'plugin-demo', name:'演示' }])
})

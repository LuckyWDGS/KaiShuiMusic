import { after, before, test } from 'node:test'
import assert from 'node:assert/strict'
import { createServer } from 'vite'

let server, createPluginList, sourceName

before(async () => {
  server = await createServer({ server: { middlewareMode:true, hmr:false, ws:false, watch:null }, appType:'custom' })
  ;({ createPluginList } = await server.ssrLoadModule('/src/utils/pluginList.ts'))
  ;({ sourceName } = await server.ssrLoadModule('/src/utils/format.ts'))
})
after(async () => { await server.close() })

const status = (extra = {}) => ({
  id:'plugin-demo', name:'演示', version:'1.0.0', enabled:true, capabilities:['search'], installed_at:1764633600, ...extra,
})

test('读取列表失败后安装成功：错误提示清除，新插件显示在列表中', async () => {
  const list = createPluginList(async () => { throw new Error('Failed to fetch') })
  await list.load()
  assert.equal(list.loaded.value, true)
  assert.equal(list.error.value, 'Failed to fetch')

  list.upsert(status({ id:'plugin-new', name:'新插件' }))
  assert.equal(list.error.value, '')
  assert.deepEqual(list.plugins.value.map((p) => p.id), ['plugin-new'])
  assert.equal(sourceName('plugin-new'), '新插件')
})

test('删除返回的完整列表同样清除错误；重新读取失败时再次显示错误', async () => {
  let fail = true
  const list = createPluginList(async () => {
    if (fail) throw new Error('boom')
    return [status()]
  })
  await list.load()
  list.set([status(), status({ id:'plugin-b', name:'乙' })])
  assert.equal(list.error.value, '')
  assert.equal(list.plugins.value.length, 2)

  list.upsert(status({ name:'演示 2' }))
  assert.deepEqual(list.plugins.value.map((p) => p.name), ['演示 2', '乙'])

  await list.load()
  assert.equal(list.error.value, 'boom')
  fail = false
  await list.load()
  assert.equal(list.error.value, '')
  assert.deepEqual(list.plugins.value.map((p) => p.id), ['plugin-demo'])
})

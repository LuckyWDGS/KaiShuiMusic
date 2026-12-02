import { after, before, test } from 'node:test'
import assert from 'node:assert/strict'
import { createServer } from 'vite'

let server, sourceName, registerSourceNames, SOURCE_NAMES

before(async () => {
  server = await createServer({ server: { middlewareMode:true, hmr:false, ws:false, watch:null }, appType:'custom' })
  ;({ sourceName, registerSourceNames, SOURCE_NAMES } = await server.ssrLoadModule('/src/utils/format.ts'))
})
after(async () => { await server.close() })

test('内置来源名称不变，未知来源退回 ID', () => {
  assert.equal(sourceName('netease'), '网易云')
  assert.equal(sourceName('local'), '本地')
  assert.equal(sourceName('plugin-unknown'), 'plugin-unknown')
  assert.equal(sourceName(''), '')
  // 原型链上的属性不能当作来源名称
  assert.equal(sourceName('constructor'), 'constructor')
  assert.equal(sourceName('__proto__'), '__proto__')
})

test('登记插件名称后可以解析，重复登记以最新名称为准', () => {
  registerSourceNames([{ id:'plugin-demo', name:'  演示音源 ' }, { id:'plugin-other', name:'其它' }])
  assert.equal(sourceName('plugin-demo'), '演示音源')
  assert.equal(sourceName('plugin-other'), '其它')
  registerSourceNames([{ id:'plugin-demo', name:'演示音源 v2' }])
  assert.equal(sourceName('plugin-demo'), '演示音源 v2')
  // 合并而非替换：删除插件后历史里的歌曲仍显示原名
  assert.equal(sourceName('plugin-other'), '其它')
})

test('插件不能覆盖内置来源名称，也不能冒充内置显示名', () => {
  registerSourceNames([
    { id:'netease', name:'假网易云' },
    { id:'local', name:'插件本地' },
    { id:'plugin-fake', name:'网易云' },
  ])
  assert.equal(sourceName('netease'), '网易云')
  assert.equal(sourceName('local'), '本地')
  assert.equal(sourceName('plugin-fake'), '网易云（插件）')
  assert.ok(Object.isFrozen(SOURCE_NAMES))
  assert.equal(SOURCE_NAMES.netease, '网易云')
})

test('无效输入被忽略，名称过长时截断', () => {
  assert.doesNotThrow(() => registerSourceNames(undefined))
  assert.doesNotThrow(() => registerSourceNames(null))
  assert.doesNotThrow(() => registerSourceNames({ id:'plugin-x', name:'x' }))
  registerSourceNames([null, 'plugin-y', { id:'plugin-y' }, { id:'plugin-z', name:'   ' }, { id:1, name:'数字' }, { id:'  ', name:'空' }])
  assert.equal(sourceName('plugin-x'), 'plugin-x')
  assert.equal(sourceName('plugin-y'), 'plugin-y')
  assert.equal(sourceName('plugin-z'), 'plugin-z')
  assert.equal(sourceName('1'), '1')

  registerSourceNames([{ id:'plugin-long', name:'长'.repeat(60) + '🎵' }])
  assert.equal(sourceName('plugin-long'), '长'.repeat(40))
})

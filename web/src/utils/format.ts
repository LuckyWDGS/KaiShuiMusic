import { reactive } from 'vue'

/** 内置来源的显示名，插件不能覆盖 */
export const SOURCE_NAMES: Readonly<Record<string, string>> = Object.freeze({
  netease: '网易云',
  qq: 'QQ音乐',
  kugou: '酷狗',
  kuwo: '酷我',
  migu: '咪咕',
  soda: '汽水',
  qianqian: '千千',
  bilibili: 'B站',
  apple: 'Apple',
  joox: 'JOOX',
  jamendo: 'Jamendo',
  fivesing: '5sing',
  local: '本地',
})

const BUILTIN_LABELS = new Set(Object.values(SOURCE_NAMES))
const MAX_DYNAMIC_NAME = 40
// 运行时登记的来源名称（音源插件，ID 形如 "plugin-xxx"）；reactive 让已渲染的名称在加载后更新
const dynamicNames = reactive(new Map<string, string>())

/**
 * 登记运行时来源（音源插件）的显示名，与已登记的名称合并：插件删除后，历史记录里它的歌曲仍显示原名。
 * 名称由插件自报，属于不可信输入：内置来源 ID 不会被覆盖，与内置显示名重名时加“（插件）”以免冒充。
 */
export function registerSourceNames(entries: readonly { id?: unknown; name?: unknown }[] | null | undefined) {
  if (!Array.isArray(entries)) return
  for (const entry of entries) {
    const id = typeof entry?.id === 'string' ? entry.id.trim() : ''
    const name = typeof entry?.name === 'string' ? Array.from(entry.name.trim()).slice(0, MAX_DYNAMIC_NAME).join('') : ''
    if (!id || !name || Object.hasOwn(SOURCE_NAMES, id)) continue
    dynamicNames.set(id, BUILTIN_LABELS.has(name) ? `${name}（插件）` : name)
  }
}

export function sourceName(s: string): string {
  if (Object.hasOwn(SOURCE_NAMES, s)) return SOURCE_NAMES[s]
  return dynamicNames.get(s) || s
}

export function formatTime(sec: number) {
  if (!isFinite(sec) || sec < 0) sec = 0
  const m = Math.floor(sec / 60)
  const s = Math.floor(sec % 60)
  return `${String(m).padStart(2, '0')}:${String(s).padStart(2, '0')}`
}

export function formatCount(n: number) {
  if (!n) return ''
  if (n >= 1e8) return `${(n / 1e8).toFixed(1)}亿`
  if (n >= 1e4) return `${(n / 1e4).toFixed(1)}万`
  return String(n)
}

export function formatSize(b: number) {
  if (b >= 1 << 20) return `${(b / (1 << 20)).toFixed(1)} MB`
  return `${Math.round(b / 1024)} KB`
}

export const songKey = (s: { source: string; id: string }) => `${s.source}:${s.id}`

/** 有的平台封面是 http，统一转 https 以免混合内容警告（汽水、网易云均支持） */
export function coverUrl(url?: string, size?: number) {
  if (!url) return ''
  let u = url.replace(/^http:\/\//, 'https://')
  if (size && /music\.126\.net/.test(u) && !u.includes('param=')) {
    u += `${u.includes('?') ? '&' : '?'}param=${size}y${size}`
  }
  // 汽水封面默认 960px，列表里请求小图更省流量（加载失败时 CoverImg 会回退原图）
  if (size && size <= 480) u = u.replace(/resize:960:960/, 'resize:360:360')
  return u
}

import { ref } from 'vue'
import { registerSourceNames } from '@/utils/format'
import type { PluginStatus } from '@/types'

/**
 * 设置页的插件列表状态。安装、启停、删除的响应都是服务端的最新数据：
 * 拿到后列表即为准确的，之前读取列表失败的提示随之清除，否则新装的插件被错误提示挡住。
 */
export function createPluginList(fetchList: () => Promise<PluginStatus[]>) {
  const plugins = ref<PluginStatus[]>([])
  const loaded = ref(false)
  const error = ref('')

  function set(list: PluginStatus[]) {
    plugins.value = list
    error.value = ''
    registerSourceNames(list)
  }

  function upsert(status: PluginStatus) {
    const list = plugins.value.slice()
    const i = list.findIndex((p) => p.id === status.id)
    if (i >= 0) list[i] = status
    else list.push(status)
    set(list)
  }

  async function load() {
    error.value = ''
    try {
      set(await fetchList())
    } catch (e) {
      error.value = (e as Error).message
    } finally {
      loaded.value = true
    }
  }

  return { plugins, loaded, error, set, upsert, load }
}

<script setup lang="ts">
import { onBeforeUnmount, onMounted, ref } from 'vue'
import { api, getServerBase, setServerBase } from '@/api'
import { platform } from '@/platform'
import { isAppShell } from '@/utils/appShell'
import { createPluginList } from '@/utils/pluginList'
import { toast } from '@/stores/toast'
import type { PluginCapability, PluginInstallSource, PluginStatus } from '@/types'

const downloadDir = ref('')
const dataDir = ref('')
const version = ref('')
const serverBase = ref(getServerBase())
// APP 内置服务，下载位置固定，也不需要连接电脑
const app = isAppShell()

onMounted(async () => {
  loadPlugins()
  try {
    const s = await api.settings()
    downloadDir.value = s.downloadDir
    dataDir.value = s.dataDir
    version.value = s.version
  } catch (e) {
    toast((e as Error).message)
  }
})

async function saveDir() {
  try {
    const s = await api.saveSettings({ downloadDir: downloadDir.value })
    downloadDir.value = s.downloadDir
    toast('已保存')
  } catch (e) {
    toast((e as Error).message)
  }
}

function saveServer() {
  setServerBase(serverBase.value.trim())
  location.reload()
}

// ---------- 音源插件 ----------

/** 与服务端一致：插件源码不超过 2 MiB */
const MAX_PLUGIN_BYTES = 2 * 1024 * 1024
const CAPABILITIES: { id: PluginCapability; label: string }[] = [
  { id: 'search', label: '搜索' },
  { id: 'stream', label: '播放' },
  { id: 'lyric', label: '歌词' },
]

const {
  plugins,
  loaded: pluginsLoaded,
  error: pluginsError,
  set: setPlugins,
  upsert: upsertPlugin,
  load: loadPlugins,
} = createPluginList(async () => (await api.plugins()).plugins)
const pluginUrl = ref('')
/** 进行中的插件操作：'url' | 'file' | 'toggle:<id>' | 'remove:<id>'；有值时禁用全部插件操作 */
const busy = ref('')
const fileInput = ref<HTMLInputElement>()
/**
 * APP 壳的 WebView 不显示 confirm() 对话框（直接返回 false），也打不开文件选择框：
 * APP 内删除改为 4 秒内再点一次确认，安装只提供网址方式。
 */
const armedRemove = ref('')
let disarmTimer: number | undefined
onBeforeUnmount(() => clearTimeout(disarmTimer))

/** 安装、删除、启停只允许在运行服务的电脑上进行；局域网设备提前说明，服务端仍会拒绝并给出原因 */
const remoteClient = (() => {
  if (app) return false
  try {
    return !['localhost', '127.0.0.1', '[::1]'].includes(new URL(getServerBase() || location.origin).hostname)
  } catch {
    return false
  }
})()


async function runPluginAction(kind: string, action: () => Promise<void>) {
  if (busy.value) return
  busy.value = kind
  try {
    await action()
  } catch (e) {
    toast((e as Error).message, 3600)
  } finally {
    busy.value = ''
  }
}

async function installFrom(from: PluginInstallSource) {
  const status = await api.installPlugin(from)
  // 同一 platform 再次安装即升级，服务端保留原启用状态
  const upgraded = plugins.value.some((p) => p.id === status.id)
  upsertPlugin(status)
  if (status.error) toast(`“${status.name}”已安装，但加载失败：${status.error}`, 4200)
  else toast(`${upgraded ? '已更新' : '已安装'}插件“${status.name}”${status.enabled ? '' : '（未启用）'}`)
}

function installFromUrl() {
  const raw = pluginUrl.value.trim()
  if (!raw || busy.value) return
  let protocol = ''
  try {
    protocol = new URL(raw).protocol
  } catch { /* 下面统一提示 */ }
  if (protocol !== 'http:' && protocol !== 'https:') {
    toast('请输入以 http:// 或 https:// 开头的插件地址')
    return
  }
  runPluginAction('url', async () => {
    await installFrom({ url: raw })
    pluginUrl.value = ''
  })
}

async function onPluginFile(e: Event) {
  const input = e.target as HTMLInputElement
  const file = input.files?.[0]
  input.value = '' // 允许再次选择同一个文件
  if (!file || busy.value) return
  if (file.size > MAX_PLUGIN_BYTES) {
    toast('插件文件超过 2 MiB，无法安装')
    return
  }
  await runPluginAction('file', async () => {
    const code = await file.text()
    if (!code.trim()) throw new Error('插件文件是空的')
    await installFrom({ code })
  })
}

function togglePlugin(p: PluginStatus) {
  runPluginAction(`toggle:${p.id}`, async () => {
    const status = await api.setPluginEnabled(p.id, !p.enabled)
    upsertPlugin(status)
    if (status.enabled && status.error) toast(`“${status.name}”已启用，但加载失败：${status.error}`, 4200)
    else toast(`${status.enabled ? '已启用' : '已停用'}插件“${status.name}”`)
  })
}

function removePlugin(p: PluginStatus) {
  if (busy.value) return
  if (app) {
    if (armedRemove.value !== p.id) {
      armedRemove.value = p.id
      clearTimeout(disarmTimer)
      disarmTimer = window.setTimeout(() => (armedRemove.value = ''), 4000)
      return
    }
    armedRemove.value = ''
    clearTimeout(disarmTimer)
  } else if (!confirm(`确定删除插件“${p.name}”吗？来自它的歌曲将不能再直接播放。`)) {
    return
  }
  runPluginAction(`remove:${p.id}`, async () => {
    setPlugins((await api.removePlugin(p.id)).plugins)
    toast(`已删除插件“${p.name}”`)
  })
}

const capabilitiesOf = (p: PluginStatus) => CAPABILITIES.filter((c) => p.capabilities.includes(c.id))

/** 主页地址由插件自报，只接受 http(s)，避免 javascript: 之类的链接 */
function safeLink(raw?: string) {
  if (!raw) return ''
  try {
    const u = new URL(raw)
    return u.protocol === 'http:' || u.protocol === 'https:' ? u.href : ''
  } catch {
    return ''
  }
}

const originText = (p: PluginStatus) => (p.origin === 'file' ? '本地文件' : p.origin || '')
const installedDate = (p: PluginStatus) =>
  p.installed_at > 0 ? new Date(p.installed_at * 1000).toLocaleDateString('zh-CN') : ''
</script>

<template>
  <div class="page settings">
    <h1 class="page-title">设置</h1>

    <section class="card">
      <h3>下载</h3>
      <label>下载保存位置</label>
      <p v-if="app" class="hint">{{ downloadDir }}</p>
      <div v-else class="row">
        <input v-model="downloadDir" placeholder="默认保存在数据目录的 data/downloads" />
        <button class="btn primary" @click="saveDir">保存</button>
      </div>
      <p class="hint">下载时会自动选择可完整播放的音源{{ app ? '' : '，并尽量写入封面和歌词（需要本机安装 ffmpeg）' }}。</p>
    </section>

    <section v-if="!app && (platform !== 'pc' || serverBase)" class="card">
      <h3>连接电脑</h3>
      <label>服务地址（手机 / 电视连接局域网内运行开水音乐的电脑）</label>
      <div class="row">
        <input v-model="serverBase" placeholder="例如 http://192.168.1.10:8686，留空表示本机" />
        <button class="btn primary" @click="saveServer">连接</button>
      </div>
    </section>

    <section class="card plugins">
      <h3>音源插件</h3>
      <p class="hint">
        开水音乐不附带任何插件，也不提供插件仓库地址。插件由你自行从网址或本地文件安装，兼容 MusicFree 插件协议的子集（搜索、播放、歌词）。请只安装来源可信的插件。
      </p>
      <p class="hint">
        插件可以访问公网，但不能访问本机和局域网；插件给出的每个播放地址仍会验证为完整歌曲，试听片段不会被当作完整版播放。
      </p>
      <p v-if="remoteClient" class="notice">当前设备通过局域网连接开水音乐，插件需要在运行服务的电脑上安装、启用或删除。</p>

      <p v-if="!pluginsLoaded" class="hint">正在读取插件…</p>
      <div v-else-if="pluginsError" class="warn warn-row">
        <span>读取插件列表失败：{{ pluginsError }}</span>
        <button class="btn small" :disabled="!!busy" @click="loadPlugins">重试</button>
      </div>
      <p v-else-if="!plugins.length" class="empty-hint">还没有安装插件</p>
      <ul v-else class="plugin-list">
        <li v-for="p in plugins" :key="p.id" class="plugin" :class="{ off: !p.enabled }">
          <div class="plugin-info">
            <div class="plugin-title">
              <span class="plugin-name">{{ p.name }}</span>
              <span v-if="p.version" class="plugin-version">v{{ p.version }}</span>
            </div>
            <p v-if="p.author || installedDate(p) || safeLink(p.homepage)" class="plugin-meta">
              <span v-if="p.author">作者：{{ p.author }}</span>
              <span v-if="installedDate(p)">安装于 {{ installedDate(p) }}</span>
              <a v-if="safeLink(p.homepage)" :href="safeLink(p.homepage)" target="_blank" rel="noopener noreferrer">主页</a>
            </p>
            <p v-if="p.description" class="plugin-desc">{{ p.description }}</p>
            <p v-if="originText(p)" class="plugin-origin" :title="p.origin">安装来源：{{ originText(p) }}</p>
            <div v-if="capabilitiesOf(p).length" class="chips">
              <span v-for="c in capabilitiesOf(p)" :key="c.id" class="chip">{{ c.label }}</span>
            </div>
            <p v-if="p.error" class="warn">加载失败：{{ p.error }}</p>
          </div>
          <div class="plugin-actions">
            <button
              class="switch"
              :class="{ on: p.enabled }"
              role="switch"
              :aria-checked="p.enabled"
              :aria-label="`启用插件“${p.name}”`"
              :disabled="!!busy"
              @click="togglePlugin(p)"
            >
              <span class="track" aria-hidden="true" />
              <span>{{ busy === `toggle:${p.id}` ? '处理中…' : p.enabled ? '已启用' : '已停用' }}</span>
            </button>
            <button
              class="btn small danger"
              :class="{ armed: armedRemove === p.id }"
              :disabled="!!busy"
              @click="removePlugin(p)"
            >
              {{ busy === `remove:${p.id}` ? '删除中…' : armedRemove === p.id ? '再点一次删除' : '删除' }}
            </button>
          </div>
        </li>
      </ul>

      <div class="install">
        <label for="plugin-url">从网址安装</label>
        <div class="row">
          <input
            id="plugin-url"
            v-model="pluginUrl"
            type="url"
            inputmode="url"
            placeholder="插件脚本地址，例如 https://example.com/plugin.js"
            :disabled="!!busy"
            @keydown.enter="installFromUrl"
          />
          <button class="btn primary" :disabled="!!busy || !pluginUrl.trim()" @click="installFromUrl">
            {{ busy === 'url' ? '安装中…' : '安装' }}
          </button>
        </div>
        <template v-if="!app">
          <input ref="fileInput" type="file" accept=".js,text/javascript,application/javascript" hidden @change="onPluginFile" />
          <button class="btn file-btn" :disabled="!!busy" @click="fileInput?.click()">
            {{ busy === 'file' ? '安装中…' : '从本地 .js 文件安装' }}
          </button>
        </template>
      </div>
    </section>

    <section class="card">
      <h3>关于</h3>
      <p>开水音乐 v{{ version }} · 免登录，打开即听</p>
      <p v-if="!app" class="hint">数据目录：{{ dataDir }}</p>
      <p class="hint">
        内置遗留来源：<a href="https://music.gdstudio.xyz/" target="_blank" rel="noopener noreferrer">GD音乐台（music.gdstudio.xyz）</a>，以及基于开源项目
        <a href="https://github.com/guohuiyuan/go-music-dl" target="_blank" rel="noopener noreferrer">go-music-dl</a>（AGPL-3.0）的音乐源能力。
      </p>
      <p class="hint">音乐版权归各平台及权利人所有，仅供个人学习交流使用。</p>
    </section>
  </div>
</template>

<style scoped>
.settings { max-width: 760px; }
.card { background: var(--bg-elevated); border-radius: var(--radius); padding: 20px 24px; margin-bottom: 18px; }
h3 { margin: 0 0 14px; font-size: 16px; }
label { display: block; font-size: 13px; color: var(--text-2); margin-bottom: 8px; }
.row { display: flex; gap: 10px; }
input {
  flex: 1; min-width: 0; height: 36px; padding: 0 12px; border-radius: 8px; border: 1px solid var(--border);
  background: rgba(255, 255, 255, .04); outline: none; user-select: text;
}
input:focus { border-color: var(--accent); }
input:disabled { opacity: .6; }
p { margin: 6px 0; font-size: 14px; }
.hint { font-size: 12px; color: var(--text-3); line-height: 1.7; }
.hint a { color: var(--accent); }
.hint { word-break: break-all; }

/* 音源插件 */
.btn:disabled, .switch:disabled { opacity: .5; cursor: default; }
.btn:disabled:active { transform: none; }
.btn.small { height: 32px; padding: 0 14px; font-size: 13px; flex: none; }
.btn.danger { color: var(--danger); }
.btn.danger.armed { background: var(--danger); color: #fff; }
.notice {
  margin: 10px 0; padding: 8px 12px; border-radius: var(--radius-sm); background: var(--bg-hover);
  font-size: 12px; line-height: 1.6; color: var(--text-2);
}
.warn {
  margin: 8px 0 0; padding: 8px 12px; border-radius: var(--radius-sm);
  background: rgba(255, 176, 32, .1); color: #ffc552; font-size: 12px; line-height: 1.6; word-break: break-word;
}
.warn-row { display: flex; align-items: center; justify-content: space-between; gap: 12px; margin: 14px 0 0; }
.empty-hint { margin: 14px 0 0; padding: 18px 0; text-align: center; font-size: 13px; color: var(--text-3); }
.plugin-list { list-style: none; margin: 14px 0 0; padding: 0; display: flex; flex-direction: column; gap: 10px; }
.plugin {
  display: flex; align-items: flex-start; gap: 16px; padding: 14px 16px;
  border-radius: var(--radius-sm); background: var(--bg-hover);
}
.plugin-info { flex: 1; min-width: 0; }
.plugin-title { display: flex; align-items: baseline; flex-wrap: wrap; gap: 4px 8px; }
.plugin-name { font-size: 15px; font-weight: 600; word-break: break-word; }
.plugin.off .plugin-name { color: var(--text-2); }
.plugin-version { font-size: 12px; color: var(--text-3); }
.plugin-meta { display: flex; flex-wrap: wrap; gap: 2px 14px; margin: 4px 0 0; font-size: 12px; color: var(--text-2); }
.plugin-meta a { color: var(--accent); }
.plugin-desc {
  margin: 6px 0 0; font-size: 12px; line-height: 1.6; color: var(--text-2); word-break: break-word;
  display: -webkit-box; -webkit-line-clamp: 2; line-clamp: 2; -webkit-box-orient: vertical; overflow: hidden;
}
.plugin-origin {
  margin: 4px 0 0; font-size: 12px; color: var(--text-3);
  overflow: hidden; text-overflow: ellipsis; white-space: nowrap; user-select: text;
}
.chips { display: flex; flex-wrap: wrap; gap: 6px; margin-top: 8px; }
.chip {
  display: inline-flex; align-items: center; height: 22px; padding: 0 9px; border-radius: 11px;
  background: var(--bg-active); font-size: 12px; color: var(--text-2);
}
.plugin-actions { display: flex; align-items: center; gap: 12px; flex: none; }
.switch { display: inline-flex; align-items: center; gap: 8px; height: 32px; font-size: 13px; color: var(--text-2); }
.switch .track {
  position: relative; flex: none; width: 38px; height: 22px; border-radius: 11px;
  background: var(--bg-active); transition: background .15s;
}
.switch .track::after {
  content: ''; position: absolute; top: 3px; left: 3px; width: 16px; height: 16px; border-radius: 50%;
  background: var(--text-2); transition: transform .15s, background .15s;
}
.switch.on { color: var(--text); }
.switch.on .track { background: #e9e9e9; }
.switch.on .track::after { transform: translateX(16px); background: #121212; }
.install { display: flex; flex-direction: column; gap: 10px; margin-top: 18px; }
.install label { margin-bottom: 0; }
.file-btn { align-self: flex-start; }

@media (max-width: 760px) {
  .card { padding: 16px; }
}
/* 窄屏（手机竖屏）：插件信息与操作上下排列，安装控件占满整行 */
@media (max-width: 560px) {
  .plugin { flex-direction: column; align-items: stretch; gap: 10px; padding: 12px; }
  .plugin-actions { justify-content: space-between; }
  .install .row { flex-direction: column; }
  .install .row input { flex: none; }
  .install .btn { justify-content: center; }
  .file-btn { align-self: stretch; }
  .warn-row { flex-direction: column; align-items: stretch; }
}
</style>

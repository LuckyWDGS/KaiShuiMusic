// 与后端（music-lib model）一致的数据结构

export interface Song {
  id: string
  name: string
  artist: string
  album: string
  album_id?: string
  duration: number
  source: string
  cover: string
  link?: string
  extra?: Record<string, string>
  is_vip?: boolean
}

/** 一个平台返回的一批搜索结果 */
export interface SearchChunk {
  source?: string
  songs?: Song[]
  playlists?: Playlist[]
  parsed?: boolean
}

export interface Playlist {
  id: string
  name: string
  cover: string
  track_count: number
  play_count: number
  creator?: string
  description?: string
  source: string
  link?: string
  extra?: Record<string, string>
}

export interface TopList {
  id: string
  name: string
  cover: string
  description?: string
  update_frequency?: string
  track_count: number
  source: string
  extra?: Record<string, string>
}

export interface PlaylistCategory {
  id: string
  name: string
  group: string
  source: string
  hot?: boolean
}

export type DetailKind = 'playlist' | 'album' | 'toplist'

export interface SavedPlaylist extends Playlist {
  kind: DetailKind
}

export interface CreatedPlaylist {
  id: string
  name: string
  songs: Song[]
  created_at: number
}

export interface LibraryData {
  likes: Song[]
  history: Song[]
  playlists: SavedPlaylist[]
  created: CreatedPlaylist[]
}

export interface Home {
  playlists: Playlist[]
  toplists: TopList[]
  categories: PlaylistCategory[]
}

export interface Resolved {
  song: Song
  preview: boolean
  switched: boolean
  expires_at?: number
}

export interface SourceInfo {
  id: string
  name: string
}

/** GET /api/sources；plugins 为已安装的音源插件（旧版服务没有这个字段） */
export interface SourceCatalog {
  song: SourceInfo[]
  playlist: SourceInfo[]
  album: SourceInfo[]
  toplist: SourceInfo[]
  all: SourceInfo[]
  plugins?: SourceInfo[]
}

/** 插件导出的能力：search → 搜索，stream → 播放（getMediaSource），lyric → 歌词 */
export type PluginCapability = 'search' | 'stream' | 'lyric'

/** 音源插件状态，与服务端 plugin.Status 一致 */
export interface PluginStatus {
  /** "plugin-" 开头，同时也是插件歌曲的 source */
  id: string
  name: string
  version?: string
  author?: string
  homepage?: string
  description?: string
  enabled: boolean
  capabilities: PluginCapability[]
  /** 安装来源：URL，或本地文件安装时为 "file" */
  origin?: string
  /** 安装时间，unix 秒 */
  installed_at: number
  /** 加载失败的原因；有值时插件不会被使用 */
  error?: string
}

/** 安装插件：二选一，传源码或脚本地址 */
export type PluginInstallSource = { code: string } | { url: string }

export type SearchType = 'song' | 'playlist' | 'album'

/** 听歌模式频道 */
export interface Station {
  id: string
  kind: 'toplist' | 'playlist' | 'category' | 'local'
  name: string
  desc?: string
  icon?: string
  cover?: string
}

"use strict";
// 仿照 MusicFree 插件常见的 tsc 编译产物：CommonJS、require("axios").default、async/await、数字 ID。
// __API__ 由测试替换成 httptest 服务器地址，__VERSION__ 替换成版本号。
Object.defineProperty(exports, "__esModule", { value: true });
const axios_1 = require("axios");
const API = "__API__";
const http = axios_1.default.create({
    baseURL: API,
    timeout: 5000,
    headers: {
        "User-Agent": "KaiShuiTest/Agent",
        Referer: API + "/",
    },
});

function formatMusicItem(raw) {
    var _a, _b;
    return {
        id: raw.songId,
        title: raw.name,
        artist: raw.singers.map((s) => s.name).join("/"),
        album: (_a = raw.album) === null || _a === void 0 ? void 0 : _a.name,
        artwork: (_b = raw.album) === null || _b === void 0 ? void 0 : _b.cover,
        duration: raw.interval / 1000,
        hash: raw.hash,
        vip: !!raw.vip,
    };
}

async function search(query, page, type) {
    if (type !== "music") {
        return { isEnd: true, data: [] };
    }
    const { data } = await http.get("/search", {
        params: { keyword: query, page, pagesize: 2 },
    });
    if (data.code !== 0) {
        throw new Error("search failed: " + data.msg);
    }
    console.log(`search ${query} page ${page}: ${data.list.length} items`);
    return {
        isEnd: page * 2 >= data.total,
        data: data.list.map(formatMusicItem),
    };
}

async function getMediaSource(musicItem, quality) {
    const res = await http.post("/song/url", {
        id: musicItem.id,
        hash: musicItem.hash,
        quality,
    });
    if (!res.data.url) {
        return null;
    }
    return {
        url: res.data.url,
        headers: {
            Referer: API + "/",
            Range: "bytes=0-",
            Host: "evil.example",
            Connection: "close",
            "X-Play-Token": res.data.token,
        },
        userAgent: "KaiShuiTest/Player",
    };
}

async function getLyric(musicItem) {
    const res = await http.post("/lyric", { id: musicItem.id, fmt: "lrc" }, {
        headers: { "Content-Type": "application/x-www-form-urlencoded" },
        responseType: "text",
    });
    const body = JSON.parse(res.data);
    return { rawLrc: body.lrc, translation: body.trans };
}

module.exports = {
    platform: "开水演示 Demo",
    version: "__VERSION__",
    author: "KaiShui",
    srcUrl: "https://example.com/demo.js",
    description: "测试用插件",
    hosts: ["demo.test"],
    supportedSearchType: ["music"],
    search,
    getMediaSource,
    getLyric,
};

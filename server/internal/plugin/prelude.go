package plugin

import "github.com/dop251/goja"

// preludeSource 在插件代码之前运行于同一个 VM：先保存内置函数的引用（插件之后改写
// 全局对象也不影响宿主的辅助函数），安装 console / env，再返回宿主使用的辅助函数和
// axios 精简实现。真正的网络请求由 Go 实现的 nativeHTTP 完成，它不暴露给插件全局作用域。
//
// axios 外壳负责合并配置、拼接 URL 与查询串、序列化请求体、解析响应和按状态码拒绝；
// nativeHTTP 只接收已经整理好的 {url, method, headers: [[k, v]...], body, timeout}，
// 返回 {status, statusText, headers, body} 或 {error, code}。
const preludeSource = `(function (nativeHTTP, nativeLog, appVersion) {
	"use strict";
	var G = globalThis;
	var stringifyJSON = JSON.stringify, parseJSON = JSON.parse;
	var S = String, N = Number, isArray = Array.isArray, keys = Object.keys, create = Object.create;
	var ErrorCtor = Error, PromiseCtor = Promise, DateCtor = Date;
	var encode = encodeURIComponent;
	var absoluteURL = /^([a-z][a-z\d+\-.]*:)?\/\//i;
	var formType = /application\/x-www-form-urlencoded/i;

	function isObject(v) { return v !== null && typeof v === "object"; }
	function lower(s) { return S(s).toLowerCase(); }
	function push(list, v) { list[list.length] = v; }
	function join(list, sep) {
		var out = "";
		for (var i = 0; i < list.length; i++) out += (i ? sep : "") + list[i];
		return out;
	}
	function assign(target, src) {
		if (isObject(src)) {
			var ks = keys(src);
			for (var i = 0; i < ks.length; i++) target[ks[i]] = src[ks[i]];
		}
		return target;
	}
	function resolved(v) { return new PromiseCtor(function (ok) { ok(v); }); }
	function rejected(e) { return new PromiseCtor(function (ok, fail) { fail(e); }); }

	// ---- console / env ----
	function show(v) {
		if (typeof v === "string") return v;
		try {
			if (isObject(v) && !(v instanceof ErrorCtor)) {
				var s = stringifyJSON(v);
				if (s !== undefined) return s;
			}
			return S(v);
		} catch (e) {
			return "[无法显示的值]";
		}
	}
	function logger(level) {
		return function () {
			var parts = [];
			for (var i = 0; i < arguments.length; i++) push(parts, show(arguments[i]));
			nativeLog(level, join(parts, " "));
		};
	}
	G.console = { log: logger("log"), info: logger("info"), warn: logger("warn"), error: logger("error"), debug: logger("debug") };
	G.env = { appVersion: appVersion, os: "kaishui", lang: "zh-CN", getUserVariables: function () { return {}; } };

	// ---- axios ----
	var methodKeys = create(null);
	methodKeys.common = methodKeys.get = methodKeys.post = methodKeys.put = methodKeys.patch = true;
	methodKeys["delete"] = methodKeys.head = methodKeys.options = true;

	function axiosError(message, code, cfg, response) {
		var err = new ErrorCtor(message);
		err.isAxiosError = true;
		err.code = code;
		err.config = cfg;
		if (response !== undefined) {
			err.response = response;
			err.status = response.status;
		}
		return err;
	}
	function mergeHeaders(target, src) {
		if (!isObject(src)) return;
		var ks = keys(src);
		for (var i = 0; i < ks.length; i++) {
			var k = ks[i], v = src[k];
			if (methodKeys[lower(k)] === true && isObject(v)) target[k] = assign(assign({}, target[k]), v);
			else target[k] = v;
		}
	}
	function mergeConfig(a, b) {
		var out = assign(assign({}, a), b), headers = {};
		if (isObject(a)) mergeHeaders(headers, a.headers);
		if (isObject(b)) mergeHeaders(headers, b.headers);
		out.headers = headers;
		return out;
	}
	// headerList 把 headers（含 axios 风格的 common / get / post 子对象）压平成 [[名, 值]]，
	// 同名（不区分大小写）后者覆盖前者。
	function headerList(h, method) {
		var out = [], index = create(null);
		function add(src) {
			if (!isObject(src)) return;
			var ks = keys(src);
			for (var i = 0; i < ks.length; i++) {
				var k = ks[i], v = src[k], lk = lower(k);
				if (v === undefined || v === null || isObject(v) || typeof v === "function") continue;
				var pair = [k, S(v)];
				if (index[lk] !== undefined) out[index[lk]] = pair;
				else { index[lk] = out.length; push(out, pair); }
			}
		}
		if (isObject(h)) {
			add(h.common);
			add(h[lower(method)]);
			add(h);
		}
		return out;
	}
	function headerValue(list, name) {
		for (var i = 0; i < list.length; i++) if (lower(list[i][0]) === name) return list[i][1];
		return undefined;
	}
	function encodeParam(v) {
		return encode(v).replace(/%3A/gi, ":").replace(/%24/g, "$").replace(/%2C/gi, ",")
			.replace(/%20/g, "+").replace(/%5B/gi, "[").replace(/%5D/gi, "]");
	}
	function paramText(v) {
		if (v instanceof DateCtor) return v.toISOString();
		if (isObject(v)) return stringifyJSON(v);
		return S(v);
	}
	function encodePairs(obj, enc) {
		var parts = [], ks = keys(obj);
		for (var i = 0; i < ks.length; i++) {
			var k = ks[i], v = obj[k];
			if (v === undefined || v === null) continue;
			if (isArray(v)) {
				for (var j = 0; j < v.length; j++) {
					if (v[j] !== undefined && v[j] !== null) push(parts, enc(k) + "[]=" + enc(paramText(v[j])));
				}
			} else {
				push(parts, enc(k) + "=" + enc(paramText(v)));
			}
		}
		return join(parts, "&");
	}
	function buildURL(cfg) {
		var url = cfg.url === undefined || cfg.url === null ? "" : S(cfg.url);
		var base = cfg.baseURL;
		if (base !== undefined && base !== null && base !== "" && !absoluteURL.test(url)) {
			base = S(base);
			url = url ? base.replace(/\/?\/$/, "") + "/" + url.replace(/^\/+/, "") : base;
		}
		var hash = url.indexOf("#");
		if (hash >= 0) url = url.slice(0, hash);
		if (isObject(cfg.params)) {
			var qs = encodePairs(cfg.params, encodeParam);
			if (qs) url += (url.indexOf("?") === -1 ? "?" : "&") + qs;
		}
		return url;
	}
	function toWire(cfg) {
		var method = cfg.method ? S(cfg.method).toUpperCase() : "GET";
		var headers = headerList(cfg.headers, method);
		var body = null, data = cfg.data;
		if (data !== undefined && data !== null) {
			var type = headerValue(headers, "content-type");
			if (typeof data === "string") {
				body = data;
				if (type === undefined) push(headers, ["Content-Type", "application/x-www-form-urlencoded"]);
			} else if (type !== undefined && formType.test(type) && isObject(data) && !isArray(data)) {
				body = encodePairs(data, encode);
			} else {
				body = stringifyJSON(data);
				if (body === undefined) body = null;
				else if (type === undefined) push(headers, ["Content-Type", "application/json"]);
			}
		}
		var timeout = N(cfg.timeout);
		return { url: buildURL(cfg), method: method, headers: headers, body: body, timeout: timeout > 0 ? timeout : 0 };
	}
	function dispatch(cfg) {
		var wire, raw, response, ok;
		try {
			wire = toWire(cfg);
		} catch (e) {
			return rejected(e);
		}
		raw = nativeHTTP(wire);
		if (raw.error !== undefined) return rejected(axiosError(raw.error, raw.code, cfg));
		response = { data: raw.body, status: raw.status, statusText: raw.statusText, headers: raw.headers, config: cfg, request: {} };
		if (cfg.responseType !== "text") {
			try { response.data = parseJSON(raw.body); } catch (e) {}
		}
		try {
			if (cfg.validateStatus === null) ok = true;
			else if (typeof cfg.validateStatus === "function") ok = !!cfg.validateStatus(raw.status);
			else ok = raw.status >= 200 && raw.status <= 299;
		} catch (e) {
			return rejected(e);
		}
		if (!ok) {
			return rejected(axiosError("Request failed with status code " + raw.status,
				raw.status >= 500 ? "ERR_BAD_RESPONSE" : "ERR_BAD_REQUEST", cfg, response));
		}
		return resolved(response);
	}
	function interceptorManager() {
		var handlers = [];
		return {
			handlers: handlers,
			use: function (fulfilled, onRejected) {
				push(handlers, { fulfilled: fulfilled, rejected: onRejected });
				return handlers.length - 1;
			},
			eject: function (id) { if (handlers[id]) handlers[id] = null; },
			clear: function () { handlers.length = 0; }
		};
	}
	function makeAxios(defaults) {
		var requestHooks = interceptorManager(), responseHooks = interceptorManager();
		function send(config) {
			var cfg = mergeConfig(instance.defaults, config), chain, i, h, hooked = false;
			for (i = 0; i < requestHooks.handlers.length; i++) if (requestHooks.handlers[i]) hooked = true;
			for (i = 0; i < responseHooks.handlers.length; i++) if (responseHooks.handlers[i]) hooked = true;
			// 没有拦截器时同步发请求，返回已经结束的 Promise。
			if (!hooked) return dispatch(cfg);
			chain = resolved(cfg);
			for (i = requestHooks.handlers.length - 1; i >= 0; i--) {
				h = requestHooks.handlers[i];
				if (h) chain = chain.then(h.fulfilled, h.rejected);
			}
			chain = chain.then(dispatch);
			for (i = 0; i < responseHooks.handlers.length; i++) {
				h = responseHooks.handlers[i];
				if (h) chain = chain.then(h.fulfilled, h.rejected);
			}
			return chain;
		}
		function instance(urlOrConfig, config) {
			if (typeof urlOrConfig === "string") {
				config = assign({}, config);
				config.url = urlOrConfig;
				return send(config);
			}
			return send(urlOrConfig);
		}
		function withoutData(method) {
			return function (url, config) {
				var c = assign({}, config);
				c.url = url;
				c.method = method;
				return send(c);
			};
		}
		function withData(method) {
			return function (url, data, config) {
				var c = assign({}, config);
				c.url = url;
				c.method = method;
				c.data = data;
				return send(c);
			};
		}
		instance.defaults = defaults;
		instance.interceptors = { request: requestHooks, response: responseHooks };
		instance.request = function (urlOrConfig, config) { return instance(urlOrConfig, config); };
		instance.get = withoutData("get");
		instance["delete"] = withoutData("delete");
		instance.head = withoutData("head");
		instance.options = withoutData("options");
		instance.post = withData("post");
		instance.put = withData("put");
		instance.patch = withData("patch");
		instance.create = function (d) { return makeAxios(mergeConfig(instance.defaults, d)); };
		instance.isAxiosError = function (e) { return isObject(e) && e.isAxiosError === true; };
		instance["default"] = instance;
		return instance;
	}
	var axios = makeAxios({ headers: { common: { Accept: "application/json, text/plain, */*" } } });

	function requireModule(name) {
		if (name === "axios") return axios;
		throw new ErrorCtor("插件运行时不提供模块 " + S(name));
	}

	// ---- 宿主辅助函数 ----
	function text(v) { return typeof v === "string" ? v : typeof v === "number" ? S(v) : ""; }
	function fn(v) { return typeof v === "function" ? v : undefined; }
	function describe(module) {
		var e = module.exports, d, h, hosts = null, st, searchTypes = null, i;
		if (!isObject(e) && typeof e !== "function") return null;
		d = e["default"];
		if (typeof e.platform !== "string" && (isObject(d) || typeof d === "function")) e = d;
		h = e.hosts;
		if (isArray(h)) {
			hosts = [];
			for (i = 0; i < h.length && i < 256; i++) push(hosts, typeof h[i] === "string" ? h[i] : "");
		} else if (typeof h === "string") {
			hosts = [h];
		} else if (h !== undefined && h !== null) {
			hosts = false;
		}
		// supportedSearchType：声明了数组时只保留其中的字符串（最多 32 项）；
		// 未声明或不是数组时为 null，宿主按"支持单曲搜索"处理。
		st = e.supportedSearchType;
		if (isArray(st)) {
			searchTypes = [];
			for (i = 0; i < st.length && i < 32; i++) if (typeof st[i] === "string") push(searchTypes, st[i]);
		}
		return {
			meta: stringifyJSON({
				platform: typeof e.platform === "string" ? e.platform : null,
				version: text(e.version),
				author: text(e.author),
				srcUrl: text(e.srcUrl),
				description: text(e.description),
				hosts: hosts,
				searchTypes: searchTypes
			}),
			self: e,
			search: fn(e.search),
			getMediaSource: fn(e.getMediaSource),
			getLyric: fn(e.getLyric)
		};
	}
	return {
		require: requireModule,
		describe: describe,
		stringify: function (v) {
			var s = stringifyJSON(v);
			return s === undefined ? "null" : s;
		},
		parse: function (s) { return parseJSON(s); },
		message: function (v) {
			try {
				if (isObject(v)) {
					// Read once: a getter or Proxy may return a string to the
					// check and an object to the return.
					var m = v.message;
					if (typeof m === "string" && m !== "") return m;
					if (!(v instanceof ErrorCtor)) {
						var s = stringifyJSON(v);
						if (s !== undefined) return s;
					}
				}
				return S(v);
			} catch (e) {
				return "未知错误";
			}
		}
	};
})`

var preludeProgram = goja.MustCompile("prelude.js", preludeSource, true)

// moduleHead / moduleTail 把插件源码包成 CommonJS 模块函数。头部不换行，报错行号与源码一致。
const (
	moduleHead = "(function (exports, require, module, __filename, __dirname) {"
	moduleTail = "\n})"
)

(() => {
  "use strict";

  // CPAMC keeps client API key names only in this browser's localStorage. This
  // script stores them on the server as access.api-key-names (sha256(key) ->
  // name): it answers the panel's reads of those names from a server-backed
  // cache and copies the panel's writes to the server. Until the cache loads,
  // and after any failure, the panel's own storage stays in charge.

  const PREFIX = "api-key-names:v1:";
  const SALT = "cli-proxy-api-webui::secure-storage";
  const KEYS_PATH = "config/access/api-keys";
  const NAMES_PATH = "config/access/api-key-names";
  const FLAG = "cpa-api-key-names-migrated:";
  // Name changes (sha256(key) -> name, "" to delete) the server has not
  // accepted yet, replayed on the next page load.
  const UNSYNCED = "cpa-api-key-names-unsynced:";
  // The server rejects longer names.
  const MAX_NAME = 64;

  const SHA_K = [
    0x428a2f98, 0x71374491, 0xb5c0fbcf, 0xe9b5dba5, 0x3956c25b, 0x59f111f1, 0x923f82a4, 0xab1c5ed5,
    0xd807aa98, 0x12835b01, 0x243185be, 0x550c7dc3, 0x72be5d74, 0x80deb1fe, 0x9bdc06a7, 0xc19bf174,
    0xe49b69c1, 0xefbe4786, 0x0fc19dc6, 0x240ca1cc, 0x2de92c6f, 0x4a7484aa, 0x5cb0a9dc, 0x76f988da,
    0x983e5152, 0xa831c66d, 0xb00327c8, 0xbf597fc7, 0xc6e00bf3, 0xd5a79147, 0x06ca6351, 0x14292967,
    0x27b70a85, 0x2e1b2138, 0x4d2c6dfc, 0x53380d13, 0x650a7354, 0x766a0abb, 0x81c2c92e, 0x92722c85,
    0xa2bfe8a1, 0xa81a664b, 0xc24b8b70, 0xc76c51a3, 0xd192e819, 0xd6990624, 0xf40e3585, 0x106aa070,
    0x19a4c116, 0x1e376c08, 0x2748774c, 0x34b0bcb5, 0x391c0cb3, 0x4ed8aa4a, 0x5b9cca4f, 0x682e6ff3,
    0x748f82ee, 0x78a5636f, 0x84c87814, 0x8cc70208, 0x90befffa, 0xa4506ceb, 0xbef9a3f7, 0xc67178f2,
  ];

  // Synchronous SHA-256: storage reads are synchronous, and crypto.subtle is
  // missing outside secure contexts such as a panel served over plain HTTP.
  function sha256(text) {
    const bytes = new TextEncoder().encode(text);
    const words = new Uint32Array(((bytes.length + 72) >> 6) << 4);
    bytes.forEach((byte, i) => { words[i >> 2] |= byte << (24 - (i % 4) * 8); });
    words[bytes.length >> 2] |= 0x80 << (24 - (bytes.length % 4) * 8);
    words[words.length - 1] = bytes.length * 8;
    const hash = [0x6a09e667, 0xbb67ae85, 0x3c6ef372, 0xa54ff53a, 0x510e527f, 0x9b05688c, 0x1f83d9ab, 0x5be0cd19];
    const rotr = (x, n) => (x >>> n) | (x << (32 - n));
    const w = new Uint32Array(64);
    for (let at = 0; at < words.length; at += 16) {
      for (let i = 0; i < 64; i++) {
        const a = w[i - 15], b = w[i - 2];
        w[i] = i < 16 ? words[at + i] : (rotr(a, 7) ^ rotr(a, 18) ^ (a >>> 3)) + (rotr(b, 17) ^ rotr(b, 19) ^ (b >>> 10)) + w[i - 7] + w[i - 16];
      }
      let [a, b, c, d, e, f, g, h] = hash;
      for (let i = 0; i < 64; i++) {
        const t1 = (h + (rotr(e, 6) ^ rotr(e, 11) ^ rotr(e, 25)) + ((e & f) ^ (~e & g)) + SHA_K[i] + w[i]) | 0;
        const t2 = ((rotr(a, 2) ^ rotr(a, 13) ^ rotr(a, 22)) + ((a & b) ^ (a & c) ^ (b & c))) | 0;
        [h, g, f, e, d, c, b, a] = [g, f, e, (d + t1) | 0, c, b, a, (t1 + t2) | 0];
      }
      [a, b, c, d, e, f, g, h].forEach((value, i) => { hash[i] = (hash[i] + value) | 0; });
    }
    return hash.map((value) => (value >>> 0).toString(16).padStart(8, "0")).join("");
  }

  // Every read hashes each configured key, so results are memoized.
  const hashes = new Map();
  function sha256Hex(text) {
    let hash = hashes.get(text);
    if (hash === undefined) {
      if (hashes.size > 2000) hashes.clear();
      hash = sha256(text);
      hashes.set(text, hash);
    }
    return hash;
  }

  // The panel's own name key: sha256(JSON(["api-key-name", apiBase, key])).
  const panelHash = (apiBase, key) => sha256Hex(JSON.stringify(["api-key-name", apiBase, key]));

  // The panel writes enc::v2:: + base64(utf8(JSON) xor utf8(salt|host)).
  function encodeStored(value, host) {
    const salt = new TextEncoder().encode(`${SALT}|${host}`);
    const bytes = new TextEncoder().encode(JSON.stringify(value));
    let binary = "";
    for (let i = 0; i < bytes.length; i++) binary += String.fromCharCode(bytes[i] ^ salt[i % salt.length]);
    return `enc::v2::${btoa(binary)}`;
  }

  // Reads everything the panel reads: enc::v2, the older enc::v1 (salted with
  // the user agent too) and plain JSON.
  function decodeStored(stored, host, agent) {
    if (typeof stored !== "string") return null;
    try {
      const v1 = stored.startsWith("enc::v1::");
      if (!v1 && !stored.startsWith("enc::v2::")) return JSON.parse(stored);
      const salt = new TextEncoder().encode(v1 ? `${SALT}|${host}|${agent}` : `${SALT}|${host}`);
      const binary = atob(stored.slice(9));
      const bytes = new Uint8Array(binary.length);
      for (let i = 0; i < binary.length; i++) bytes[i] = binary.charCodeAt(i) ^ salt[i % salt.length];
      return JSON.parse(new TextDecoder().decode(bytes));
    } catch {
      return null;
    }
  }

  // Keeps the entries the panel accepts: a hex hash mapped to a non-empty name.
  function cleanNames(value) {
    const out = {};
    if (!value || typeof value !== "object" || Array.isArray(value)) return out;
    for (const [hash, name] of Object.entries(value)) {
      if (/^[a-f0-9]{64}$/.test(hash) && typeof name === "string" && name.trim()) out[hash] = name.trim();
    }
    return out;
  }

  const nameOf = (value) => (typeof value === "string" ? Array.from(value.trim()).slice(0, MAX_NAME).join("").trim() : "");

  function managementBase(apiBase, origin) {
    let base = String(apiBase || "").trim().replace(/\/+$/, "").replace(/\/v8\/management$/i, "");
    if (!base) base = origin;
    else if (!/^https?:\/\//i.test(base)) base = `http://${base}`;
    return `${base}/v8/management`;
  }

  function baseFromUrl(url, href) {
    try {
      const parsed = new URL(String(url), href);
      const at = parsed.pathname.indexOf("/v8/management");
      const rest = at < 0 ? "" : parsed.pathname.slice(at + 14);
      return at < 0 || (rest && rest[0] !== "/") ? "" : parsed.origin + parsed.pathname.slice(0, at + 14);
    } catch {
      return "";
    }
  }

  function keyFromHeader(name, value) {
    const header = String(name || "").toLowerCase();
    const text = String(value ?? "").trim();
    if (header === "authorization") return /^Bearer\s+(\S.*)$/i.exec(text)?.[1].trim() || "";
    return header === "x-management-key" ? text : "";
  }

  // Writes that can change access.api-keys: the whole config, its YAML, or
  // anything under access.
  function isConfigWrite(method, url, href) {
    if (/^(GET|HEAD)$/i.test(method || "GET")) return false;
    try {
      const path = new URL(String(url), href).pathname;
      return /^\/config(\.yaml|\/access(\/.*)?)?\/?$/.test(path.slice(path.indexOf("/v8/management") + 14));
    } catch {
      return false;
    }
  }

  let chain = Promise.resolve();
  const harness = globalThis.__cpaApiKeyNamesHarness;
  if (harness && typeof harness === "object") {
    Object.assign(harness, {
      sha256Hex, panelHash, encodeStored, decodeStored, cleanNames, managementBase, baseFromUrl, keyFromHeader,
      isConfigWrite, idle: () => chain,
    });
  }

  let store = null;
  try { store = window.localStorage; } catch { /* Storage is disabled. */ }
  const proto = window.Storage?.prototype;
  const nativeFetch = typeof window.fetch === "function" ? window.fetch.bind(window) : null;
  if (!store || !proto || !nativeFetch) return;
  const native = { get: proto.getItem, set: proto.setItem, remove: proto.removeItem };
  const agent = () => globalThis.navigator?.userAgent || "";
  const readNative = (key) => native.get.call(store, key);
  const readLocal = (key) => cleanNames(decodeStored(readNative(key), location.host, agent()));
  const normBase = (apiBase) => baseFromUrl(managementBase(apiBase, location.origin), location.href);
  const enqueue = (task) => (chain = chain.then(task).catch(() => {}));

  // One state per captured management base and key. keys are the configured
  // keys verbatim: the server hashes them as they are, the panel trimmed.
  // dirty holds names (sha256(key) -> name, "" to delete) not yet saved.
  let state = null;
  // Panel writes for name hashes that match no key the server lists yet, such
  // as a key added in the editor but not saved: hash -> { apiBase, name }.
  const pending = new Map();

  const active = (apiBase) => !!state && state.loaded && !state.failed && normBase(apiBase) === state.base;

  function serverView(s) {
    const out = { ...s.server };
    for (const [hash, name] of s.dirty) {
      if (name) out[hash] = name;
      else delete out[hash];
    }
    return out;
  }

  // Builds what the panel would have stored for apiBase: this browser's names
  // with the server's answer for every configured key, then unsaved writes.
  function synthesize(s, apiBase) {
    const out = readLocal(PREFIX + apiBase);
    const names = serverView(s);
    for (const key of s.keys) {
      const hash = panelHash(apiBase, key.trim()), name = nameOf(names[sha256Hex(key)]);
      if (name) out[hash] = name;
      else delete out[hash];
    }
    for (const [hash, entry] of pending) {
      if (entry.apiBase !== apiBase) continue;
      if (entry.name) out[hash] = entry.name;
      else delete out[hash];
    }
    return out;
  }

  // The panel's API base strings this browser uses for the loaded server.
  function localBases(s) {
    const bases = new Set();
    try {
      const apiBase = decodeStored(readNative("cli-proxy-auth"), location.host, agent())?.state?.apiBase;
      if (typeof apiBase === "string" && apiBase) bases.add(apiBase);
    } catch { /* No stored session. */ }
    for (let i = 0; i < store.length; i++) {
      const key = store.key(i);
      if (typeof key === "string" && key.startsWith(PREFIX)) bases.add(key.slice(PREFIX.length));
    }
    return [...bases].filter((apiBase) => normBase(apiBase) === s.base);
  }

  async function request(s, method, path, body) {
    const headers = { Authorization: `Bearer ${s.key}` };
    if (method !== "GET" && s.etag) headers["If-Match"] = s.etag;
    if (body) headers["Content-Type"] = "application/json";
    try {
      const response = await nativeFetch(`${s.base}/${path}`, { method, headers, cache: "no-store", body: body && JSON.stringify(body) });
      const json = await response.json().catch(() => null);
      return { ok: response.ok, status: response.status, json, etag: response.headers.get("ETag") || "" };
    } catch {
      return { ok: false, status: 0, json: null, etag: "" };
    }
  }

  // An unset map reads as 404 not_found.
  function readServer(s, response, etag) {
    if (response.status === 404) s.server = {};
    else if (response.ok && response.json && typeof response.json === "object" && !Array.isArray(response.json)) s.server = response.json;
    else return false;
    s.etag = response.etag || etag || s.etag;
    return true;
  }

  function setMigrated(s, done) {
    try {
      if (done) native.set.call(store, FLAG + s.base, "1");
      else native.remove.call(store, FLAG + s.base);
    } catch { /* The flag only limits repeated uploads. */ }
  }

  // The server rejected the names outright (unsupported or invalid): hand
  // storage back to the panel for this page load.
  function fail(s) {
    s.failed = true;
    // Let a later page load retry an upload that never landed.
    if (s.migrating) setMigrated(s, false);
  }

  function saveUnsynced(s) {
    try {
      if (s.dirty.size) native.set.call(store, UNSYNCED + s.base, JSON.stringify(Object.fromEntries(s.dirty)));
      else native.remove.call(store, UNSYNCED + s.base);
    } catch { /* Unsynced edits then only live until the page closes. */ }
  }

  function loadUnsynced(s) {
    let saved = null;
    try { saved = JSON.parse(readNative(UNSYNCED + s.base) || "null"); } catch { /* Ignore a damaged record. */ }
    if (!saved || typeof saved !== "object" || Array.isArray(saved)) return;
    for (const [hash, name] of Object.entries(saved)) {
      if (/^[a-f0-9]{64}$/.test(hash) && typeof name === "string" && !s.dirty.has(hash)) s.dirty.set(hash, nameOf(name));
    }
  }

  function resolvePending(s) {
    for (const [hash, entry] of pending) {
      if (normBase(entry.apiBase) !== s.base) continue;
      const key = s.keys.find((candidate) => panelHash(entry.apiBase, candidate.trim()) === hash);
      if (key === undefined) continue;
      s.dirty.set(sha256Hex(key), entry.name);
      pending.delete(hash);
    }
  }

  // Uploads names this browser has for configured keys the server lacks,
  // once per server so names deleted elsewhere are not brought back.
  function migrate(s) {
    if (readNative(FLAG + s.base)) return;
    const names = serverView(s);
    for (const apiBase of localBases(s)) {
      const local = readLocal(PREFIX + apiBase);
      for (const key of s.keys) {
        const hash = sha256Hex(key), name = nameOf(local[panelHash(apiBase, key.trim())]);
        if (!name || nameOf(names[hash]) || s.dirty.has(hash)) continue;
        s.dirty.set(hash, name);
        names[hash] = name;
      }
    }
    if (s.dirty.size) s.migrating = true;
    else setMigrated(s, true);
  }

  // Keeps this browser's copy current so the next page load starts from the
  // server's names even before the cache loads.
  function mirror(s) {
    for (const apiBase of localBases(s)) {
      const names = synthesize(s, apiBase);
      if (Object.keys(names).length) native.set.call(store, PREFIX + apiBase, encodeStored(names, location.host));
      else native.remove.call(store, PREFIX + apiBase);
    }
  }

  async function push(s) {
    if (state !== s || s.failed || !s.dirty.size) return;
    const sent = new Map(s.dirty);
    const body = () => {
      const out = { ...s.server };
      for (const [hash, name] of sent) {
        if (name) out[hash] = name;
        else delete out[hash];
      }
      return out;
    };
    const save = async () => {
      const names = body();
      if (Object.keys(names).length) return request(s, "PUT", NAMES_PATH, names);
      const response = await request(s, "DELETE", NAMES_PATH);
      return response.status === 404 ? { ...response, ok: true } : response;
    };
    let response = await save();
    if (response.status === 412 && readServer(s, await request(s, "GET", NAMES_PATH), response.etag)) response = await save();
    if (state !== s) return;
    if (!response.ok) {
      // Unsupported or invalid: give up. Anything else (offline, restart,
      // conflict) keeps the edits and retries on the next load or change.
      if (response.status === 400 || response.status === 404) return fail(s);
      return saveUnsynced(s);
    }
    s.server = body();
    if (response.etag) s.etag = response.etag;
    for (const [hash, name] of sent) if (s.dirty.get(hash) === name) s.dirty.delete(hash);
    saveUnsynced(s);
    if (s.migrating) {
      s.migrating = false;
      setMigrated(s, true);
    }
  }

  async function load(s) {
    if (state !== s || s.failed) return;
    const [keys, names] = await Promise.all([request(s, "GET", KEYS_PATH), request(s, "GET", NAMES_PATH)]);
    if (state !== s) return;
    const list = keys.status === 404 ? [] : keys.ok && Array.isArray(keys.json) ? keys.json : null;
    if (!list || !readServer(s, names, keys.etag)) return;
    s.keys = [...new Set(list.filter((key) => typeof key === "string" && key.trim()))];
    if (!s.loaded) {
      s.loaded = true;
      loadUnsynced(s);
      migrate(s);
    }
    resolvePending(s);
    try { mirror(s); } catch { /* The copy is only a head start. */ }
    await push(s);
  }

  function remember(url, name, value) {
    const key = keyFromHeader(name, value);
    const base = key ? baseFromUrl(url, location.href) : "";
    if (!base || (state && state.key === key && state.base === base)) return;
    const s = (state = { base, key, loaded: false, failed: false, keys: [], server: {}, etag: "", dirty: new Map(), migrating: false });
    enqueue(() => load(s));
  }

  // The key list changed or may have: reload it, then save names written for
  // keys that were not configured before.
  function observed(method, url, status) {
    const s = state;
    if (!s || !s.loaded || s.failed || status < 200 || status >= 300) return;
    if (baseFromUrl(url, location.href) !== s.base || !isConfigWrite(method, url, location.href) || s.reloading) return;
    s.reloading = true;
    enqueue(() => {
      s.reloading = false;
      return load(s);
    });
  }

  function recordChanges(apiBase, before, after) {
    for (const hash of new Set([...Object.keys(before), ...Object.keys(after)])) {
      if (before[hash] !== after[hash]) pending.set(hash, { apiBase, name: nameOf(after[hash]) });
    }
    const s = state;
    if (s && s.loaded && !s.failed) {
      enqueue(() => {
        resolvePending(s);
        saveUnsynced(s);
        return push(s);
      });
    }
  }

  function observeWrite(storage, key, write, next) {
    let before = null;
    try {
      if (storage === store && typeof key === "string" && key.startsWith(PREFIX)) {
        const apiBase = key.slice(PREFIX.length);
        before = { apiBase, names: active(apiBase) ? synthesize(state, apiBase) : readLocal(key) };
      }
    } catch { before = null; }
    const result = write();
    if (before) {
      try { recordChanges(before.apiBase, before.names, cleanNames(next())); } catch { /* The panel's copy is saved. */ }
    }
    return result;
  }

  try {
    proto.getItem = function (key) {
      try {
        if (this === store && typeof key === "string" && key.startsWith(PREFIX) && active(key.slice(PREFIX.length))) {
          const names = synthesize(state, key.slice(PREFIX.length));
          return Object.keys(names).length ? encodeStored(names, location.host) : null;
        }
      } catch { /* Fall back to the stored copy. */ }
      return native.get.apply(this, arguments);
    };
    proto.setItem = function (key, value) {
      return observeWrite(this, key, () => native.set.apply(this, arguments), () => decodeStored(String(value), location.host, agent()));
    };
    proto.removeItem = function (key) {
      return observeWrite(this, key, () => native.remove.apply(this, arguments), () => ({}));
    };

    const xhr = window.XMLHttpRequest?.prototype;
    if (xhr) {
      const requests = new WeakMap();
      const { open, setRequestHeader, send } = xhr;
      xhr.open = function (method, url) {
        try { requests.set(this, { method: String(method || "GET"), url }); } catch { /* Never interfere with the request. */ }
        return open.apply(this, arguments);
      };
      xhr.setRequestHeader = function (name, value) {
        try { remember(requests.get(this)?.url, name, value); } catch { /* Never interfere with the request. */ }
        return setRequestHeader.apply(this, arguments);
      };
      xhr.send = function () {
        try {
          const sent = requests.get(this);
          if (sent && isConfigWrite(sent.method, sent.url, location.href)) {
            this.addEventListener("loadend", () => {
              try { observed(sent.method, sent.url, this.status); } catch { /* Optional. */ }
            });
          }
        } catch { /* Never interfere with the request. */ }
        return send.apply(this, arguments);
      };
    }

    window.fetch = function (input, init) {
      let method = "GET", url = "";
      try {
        const req = typeof input === "string" || input instanceof URL ? null : input;
        url = req ? req.url : String(input);
        method = String(init?.method || req?.method || "GET");
        const headers = new Headers(init?.headers ?? req?.headers);
        for (const name of ["authorization", "x-management-key"]) remember(url, name, headers.get(name));
      } catch { /* Never interfere with the request. */ }
      const result = nativeFetch.apply(this, arguments);
      try {
        if (isConfigWrite(method, url, location.href)) {
          Promise.resolve(result).then((response) => observed(method, url, response?.status), () => {}).catch(() => {});
        }
      } catch { /* Never interfere with the request. */ }
      return result;
    };
  } catch { /* The panel keeps its own storage. */ }
})();

// Run with: node --test internal/managementasset/api-key-names.test.mjs
import assert from "node:assert/strict";
import { createHash } from "node:crypto";
import { readFileSync } from "node:fs";
import test from "node:test";
import vm from "node:vm";

const script = readFileSync(new URL("api-key-names.js", import.meta.url), "utf8");
const HOST = "127.0.0.1:8317";
const ORIGIN = `http://${HOST}`;
const API_BASE = ORIGIN;
const BASE = `${ORIGIN}/v8/management`;
const NAMES_KEY = `api-key-names:v1:${API_BASE}`;
const FLAG = `cpa-api-key-names-migrated:${BASE}`;

const sha = (text) => createHash("sha256").update(text, "utf8").digest("hex");
const panelHash = (key, apiBase = API_BASE) => sha(JSON.stringify(["api-key-name", apiBase, key]));
const plain = (value) => JSON.parse(JSON.stringify(value));

// The panel's writer, built independently of the script under test.
function obfuscate(value, host = HOST, extra = "") {
  const salt = new TextEncoder().encode(`cli-proxy-api-webui::secure-storage|${host}${extra}`);
  const bytes = new TextEncoder().encode(JSON.stringify(value));
  return Buffer.from(bytes.map((byte, i) => byte ^ salt[i % salt.length])).toString("base64");
}
const encV2 = (value, host) => `enc::v2::${obfuscate(value, host)}`;

// A minimal v8 config server for the two paths the script uses plus a panel
// config save that replaces the key list.
function createServer({ keys = [], names, unsupported = false } = {}) {
  const server = { keys, names, version: 1, requests: [] };
  server.etag = () => `"v${server.version}"`;
  server.bump = () => { server.version += 1; };
  const reply = (status, body, etag = server.etag()) => ({
    ok: status >= 200 && status < 300,
    status,
    headers: new Headers(etag ? { ETag: etag } : {}),
    json: async () => body,
  });
  server.fetch = async (url, init = {}) => {
    const method = init.method || "GET";
    const headers = new Headers(init.headers);
    const path = new URL(url).pathname.replace("/v8/management/", "");
    const entry = { method, path, ifMatch: headers.get("If-Match"), auth: headers.get("Authorization"), body: init.body ? JSON.parse(init.body) : undefined };
    server.requests.push(entry);
    if (method !== "GET" && entry.ifMatch && entry.ifMatch !== server.etag()) return reply(412, { error: "precondition_failed" });
    if (path === "config/access/api-keys" && method === "GET") return reply(200, server.keys);
    if (path === "config/access/api-key-names") {
      if (method === "GET") return server.names === undefined || unsupported ? reply(404, { error: "not_found" }, "") : reply(200, server.names);
      if (unsupported) return reply(400, { error: "invalid_config" });
      if (method === "PUT") server.names = entry.body;
      if (method === "DELETE") server.names = undefined;
      server.bump();
      return reply(200, { status: "ok" });
    }
    if (path === "config" && method === "PATCH") {
      server.keys = entry.body.access["api-keys"];
      server.bump();
      return reply(200, { status: "ok" });
    }
    return reply(404, { error: "not_found" });
  };
  server.writes = () => server.requests.filter((r) => r.method !== "GET" && r.path === "config/access/api-key-names");
  return server;
}

// Each call is a fresh page load sharing only the given localStorage contents.
function load(server, initial = new Map(), extra = {}) {
  class Storage {
    constructor(map) { this.map = map; }
    getItem(key) { return this.map.has(key) ? this.map.get(key) : null; }
    setItem(key, value) { this.map.set(key, String(value)); }
    removeItem(key) { this.map.delete(key); }
    key(i) { return [...this.map.keys()][i] ?? null; }
    get length() { return this.map.size; }
  }
  const harness = {};
  const context = {
    __cpaApiKeyNamesHarness: harness, Storage, localStorage: new Storage(initial), sessionStorage: new Storage(new Map()),
    location: { host: HOST, origin: ORIGIN, href: `${ORIGIN}/management.html#/config` },
    fetch: server ? (...args) => server.fetch(...args) : undefined, Headers, URL, TextEncoder, TextDecoder, atob, btoa, ...extra,
  };
  context.window = context;
  vm.runInNewContext(script, context);
  const settle = async () => {
    for (let i = 0; i < 5; i++) {
      await new Promise((resolve) => setImmediate(resolve));
      await harness.idle();
    }
  };
  // The panel's first management request carries its key.
  const login = async () => {
    await context.fetch(`${BASE}/config`, { headers: { Authorization: "Bearer mgmt-key" } });
    await settle();
  };
  const readNames = () => harness.decodeStored(context.localStorage.getItem(NAMES_KEY), HOST, "");
  const writeNames = (names) => context.localStorage.setItem(NAMES_KEY, encV2(names));
  return { h: harness, context, storage: initial, settle, login, readNames, writeNames };
}

const { h } = load(null);

test("SHA-256 matches node:crypto across padding boundaries and UTF-8", () => {
  for (const text of ["", "abc", "a".repeat(55), "a".repeat(56), "a".repeat(64), "b".repeat(119), "sk-ü键🔑", "x".repeat(1000)]) {
    assert.equal(h.sha256Hex(text), sha(text), `length ${text.length}`);
  }
  assert.equal(h.panelHash(API_BASE, "sk-a"), panelHash("sk-a"));
});

test("encodes and decodes the panel's storage formats", () => {
  const names = { [panelHash("sk-a")]: "Lâptop 键" };
  assert.equal(h.encodeStored(names, HOST), encV2(names));
  assert.deepEqual(plain(h.decodeStored(encV2(names), HOST, "")), names);
  assert.deepEqual(plain(h.decodeStored(`enc::v1::${obfuscate(names, HOST, "|UA/1")}`, HOST, "UA/1")), names);
  assert.deepEqual(plain(h.decodeStored(JSON.stringify(names), HOST, "")), names);
  assert.equal(h.decodeStored(encV2(names), "other:1", ""), null);
  assert.equal(h.decodeStored(null, HOST, ""), null);
  assert.deepEqual(plain(h.cleanNames({ [panelHash("a")]: " A ", [panelHash("b")]: " ", short: "x", [panelHash("c")]: 3 })), { [panelHash("a")]: "A" });
});

test("recognizes the panel's writes that can change the key list", () => {
  const href = `${ORIGIN}/management.html`;
  for (const [method, path] of [["PATCH", "/config"], ["PUT", "/config.yaml"], ["PUT", "/config/access/api-keys"], ["DELETE", "/config/access"]]) {
    assert.equal(h.isConfigWrite(method, `/v8/management${path}`, href), true, path);
  }
  assert.equal(h.isConfigWrite("GET", "/v8/management/config", href), false);
  assert.equal(h.isConfigWrite("PUT", "/v8/management/config/routing/strategy", href), false);
  assert.equal(h.isConfigWrite("POST", "/v8/management/models/refresh", href), false);
});

test("serves server names in the panel's format and mirrors them locally", async () => {
  const unknown = "f".repeat(64);
  const server = createServer({ keys: ["sk-a", "sk-b"], names: { [sha("sk-a")]: "Laptop" } });
  const storage = new Map([
    [FLAG, "1"],
    [NAMES_KEY, encV2({ [panelHash("sk-a")]: "Old", [panelHash("sk-b")]: "Deleted elsewhere", [unknown]: "Draft" })],
  ]);
  const page = load(server, storage);
  // Before the cache loads the panel reads its own copy.
  assert.equal(page.readNames()[panelHash("sk-a")], "Old");
  await page.login();
  assert.deepEqual(plain(page.readNames()), { [panelHash("sk-a")]: "Laptop", [unknown]: "Draft" });
  assert.deepEqual(plain(page.h.decodeStored(storage.get(NAMES_KEY), HOST, "")), { [panelHash("sk-a")]: "Laptop", [unknown]: "Draft" });
  assert.equal(server.writes().length, 0);
  // Other storage areas and other servers' names pass through.
  assert.equal(page.context.localStorage.getItem("api-key-names:v1:http://other:8317"), null);
  page.context.sessionStorage.setItem(NAMES_KEY, "x");
  assert.equal(page.context.sessionStorage.getItem(NAMES_KEY), "x");
});

test("saves the panel's name edits to the server without raw keys", async () => {
  const server = createServer({ keys: ["sk-a", "sk-b"], names: { [sha("sk-a")]: "Laptop", ["e".repeat(64)]: "Removed key" } });
  const page = load(server, new Map([[FLAG, "1"]]));
  await page.login();
  // The panel's Yge: read, change one entry, write the whole map.
  page.writeNames({ ...page.readNames(), [panelHash("sk-b")]: "Phone" });
  await page.settle();
  const [put] = server.writes();
  assert.equal(put.method, "PUT");
  assert.equal(put.ifMatch, '"v1"');
  assert.equal(put.auth, "Bearer mgmt-key");
  assert.deepEqual(put.body, { [sha("sk-a")]: "Laptop", ["e".repeat(64)]: "Removed key", [sha("sk-b")]: "Phone" });
  assert.ok(!JSON.stringify(server.requests.map((r) => r.body)).includes("sk-"));
  assert.equal(page.readNames()[panelHash("sk-b")], "Phone");

  const names = page.readNames();
  delete names[panelHash("sk-a")];
  page.writeNames(names);
  await page.settle();
  assert.equal(server.writes()[1].ifMatch, '"v2"');
  assert.deepEqual(server.names, { ["e".repeat(64)]: "Removed key", [sha("sk-b")]: "Phone" });
});

test("deletes the server map when the panel removes the last name", async () => {
  const server = createServer({ keys: ["sk-a"], names: { [sha("sk-a")]: "Laptop" } });
  const page = load(server, new Map([[FLAG, "1"]]));
  await page.login();
  page.context.localStorage.removeItem(NAMES_KEY);
  await page.settle();
  assert.deepEqual(server.writes().map((r) => r.method), ["DELETE"]);
  assert.equal(server.names, undefined);
  assert.equal(page.context.localStorage.getItem(NAMES_KEY), null);
});

test("refetches and retries once when another writer changed the config", async () => {
  const server = createServer({ keys: ["sk-a", "sk-b"], names: { [sha("sk-a")]: "Laptop" } });
  const page = load(server, new Map([[FLAG, "1"]]));
  await page.login();
  server.names = { ...server.names, [sha("sk-c")]: "Elsewhere" };
  server.bump();
  page.writeNames({ ...page.readNames(), [panelHash("sk-b")]: "Phone" });
  await page.settle();
  const writes = server.writes();
  assert.deepEqual(writes.map((r) => r.ifMatch), ['"v1"', '"v2"']);
  assert.deepEqual(server.names, { [sha("sk-a")]: "Laptop", [sha("sk-c")]: "Elsewhere", [sha("sk-b")]: "Phone" });
});

test("holds names for unsaved keys until the panel saves the key list", async () => {
  const server = createServer({ keys: ["sk-a"], names: {} });
  const page = load(server, new Map([[FLAG, "1"]]));
  await page.login();
  page.writeNames({ ...page.readNames(), [panelHash("sk-new")]: "New laptop" });
  await page.settle();
  assert.equal(server.writes().length, 0);
  assert.equal(page.readNames()[panelHash("sk-new")], "New laptop");
  await page.context.fetch(`${BASE}/config`, { method: "PATCH", headers: { Authorization: "Bearer mgmt-key" }, body: JSON.stringify({ access: { "api-keys": ["sk-a", "sk-new"] } }) });
  server.keys = ["sk-a", "sk-new"];
  await page.settle();
  assert.deepEqual(server.names, { [sha("sk-new")]: "New laptop" });
});

test("migrates this browser's names once, keeping the server's on conflict", async () => {
  const server = createServer({ keys: ["sk-a", "sk-b", "sk-c"], names: { [sha("sk-a")]: "Server name" } });
  const storage = new Map([
    [NAMES_KEY, encV2({ [panelHash("sk-a")]: "Local name", [panelHash("sk-b")]: "Phone" })],
    ["api-key-names:v1:http://other:8317", encV2({ [panelHash("sk-c", "http://other:8317")]: "Other server" })],
  ]);
  const page = load(server, storage);
  await page.login();
  assert.deepEqual(server.names, { [sha("sk-a")]: "Server name", [sha("sk-b")]: "Phone" });
  assert.equal(storage.get(FLAG), "1");
  assert.equal(page.readNames()[panelHash("sk-a")], "Server name");

  // A name deleted elsewhere is not brought back by the next page load.
  server.names = { [sha("sk-a")]: "Server name" };
  storage.set(NAMES_KEY, encV2({ [panelHash("sk-b")]: "Phone" }));
  const next = load(server, storage);
  await next.login();
  assert.equal(server.writes().length, 1);
  assert.equal(next.readNames()[panelHash("sk-b")], undefined);
});

test("falls back to local storage when the server cannot store names", async () => {
  const server = createServer({ keys: ["sk-a"], unsupported: true });
  const storage = new Map([[NAMES_KEY, encV2({ [panelHash("sk-a")]: "Laptop" })]]);
  const page = load(server, storage);
  await page.login();
  assert.equal(server.writes().length, 1);
  assert.equal(storage.has(FLAG), false);
  page.writeNames({ [panelHash("sk-a")]: "Renamed" });
  await page.settle();
  assert.equal(server.writes().length, 1);
  assert.equal(page.readNames()[panelHash("sk-a")], "Renamed");
});

test("leaves storage alone when the key list cannot be read", async () => {
  const server = createServer({ keys: ["sk-a"], names: { [sha("sk-a")]: "Server" } });
  server.fetch = async () => ({ ok: false, status: 401, headers: new Headers(), json: async () => ({ error: "unauthorized" }) });
  const storage = new Map([[NAMES_KEY, encV2({ [panelHash("sk-a")]: "Local" })]]);
  const page = load(server, storage);
  await page.login();
  assert.equal(page.readNames()[panelHash("sk-a")], "Local");
  page.writeNames({ [panelHash("sk-a")]: "Renamed" });
  assert.equal(page.h.decodeStored(storage.get(NAMES_KEY), HOST, "")[panelHash("sk-a")], "Renamed");
});

test("captures the key from the panel's XHR requests", async () => {
  const server = createServer({ keys: ["sk-a"], names: { [sha("sk-a")]: "Laptop" } });
  const storage = new Map([[FLAG, "1"]]);
  class XMLHttpRequest {
    open() {}
    setRequestHeader() {}
    send() {}
    addEventListener() {}
  }
  const page = load(server, storage, { XMLHttpRequest });
  const xhr = new page.context.XMLHttpRequest();
  xhr.open("GET", "/v8/management/config");
  xhr.setRequestHeader("Authorization", "Bearer mgmt-key");
  await page.settle();
  assert.equal(page.readNames()[panelHash("sk-a")], "Laptop");
});

test("hashes configured keys verbatim for the server and caps long names", async () => {
  const server = createServer({ keys: [" sk-spaced "], names: {} });
  const page = load(server, new Map([[FLAG, "1"]]));
  await page.login();
  page.writeNames({ [panelHash("sk-spaced")]: `  ${"n".repeat(63)}键🔑 ` });
  await page.settle();
  assert.deepEqual(server.names, { [sha(" sk-spaced ")]: `${"n".repeat(63)}键` });
  assert.equal(page.readNames()[panelHash("sk-spaced")], `${"n".repeat(63)}键`);
});

// Name writes fail with status until the returned function is called.
function failWrites(server, status = 500) {
  const fetch = server.fetch;
  let failing = true;
  server.fetch = async (url, init = {}) => {
    if (failing && (init.method || "GET") !== "GET" && url.endsWith("config/access/api-key-names")) {
      server.requests.push({ method: init.method, path: "failed" });
      return { ok: false, status, headers: new Headers(), json: async () => ({ error: "boom" }) };
    }
    return fetch(url, init);
  };
  return () => { failing = false; };
}

test("a transient push failure keeps the migration flag and does not resurrect deleted names", async () => {
  const server = createServer({ keys: ["sk-a", "sk-b"], names: { [sha("sk-a")]: "Laptop" } });
  const storage = new Map([[FLAG, "1"]]);
  const page = load(server, storage);
  await page.login();
  const recover = failWrites(server);
  page.writeNames({ [panelHash("sk-a")]: "Laptop", [panelHash("sk-b")]: "Phone" });
  await page.settle();
  recover();
  assert.equal(storage.get(FLAG), "1");
  // Another client deletes Laptop; the next load must not upload it again.
  server.names = { [sha("sk-b")]: "Server phone" };
  const next = load(server, storage);
  await next.login();
  assert.equal(server.names[sha("sk-a")], undefined);
  assert.equal(next.readNames()[panelHash("sk-a")], undefined);
});

test("edits that failed to save are replayed on the next load and win over the server", async () => {
  const server = createServer({ keys: ["sk-a"], names: { [sha("sk-a")]: "Laptop" } });
  const storage = new Map([[FLAG, "1"]]);
  const page = load(server, storage);
  await page.login();
  const recover = failWrites(server, 503);
  page.writeNames({ [panelHash("sk-a")]: "Desk" });
  await page.settle();
  assert.equal(server.names[sha("sk-a")], "Laptop");
  assert.equal(page.readNames()[panelHash("sk-a")], "Desk");
  recover();
  const next = load(server, storage);
  await next.login();
  assert.equal(server.names[sha("sk-a")], "Desk");
  assert.equal(next.readNames()[panelHash("sk-a")], "Desk");
  assert.equal(storage.has(`cpa-api-key-names-unsynced:${BASE}`), false);
});

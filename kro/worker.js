// Runs one of kro's engines (compiled to WebAssembly) off the main thread,
// so a runaway expression can be stopped by terminating the worker. The
// worker's name picks the engine: "graph" loads the graph engine (renders
// RGDs and Graphs), anything else the CEL engine.
//
// Loading, fastest path first:
//  1. engine.json (revalidated on every load, a few bytes) names the engine
//     by its content hash.
//  2. The engine is kept in Cache Storage under that name, so it is
//     downloaded once per engine version, not after every site deploy.
//  3. It is compiled with instantiateStreaming, which lets the browser cache
//     the compiled code as well.
const CACHE = "kro-engine";
const GRAPH = self.name === "graph";
// engine file names: kro.<hash>.wasm and kro-graph.<hash>.wasm
const FAMILY = GRAPH ? /\/kro-graph\.[^/]*\.wasm$/ : /\/kro\.[^/]*\.wasm$/;

async function manifest() {
  try {
    const res = await fetch("engine.json", { cache: "no-cache" });
    if (res.ok) {
      const m = await res.json();
      if (!GRAPH) return m;
      if (m.graph) return { wasm: m.graph.wasm, exec: m.exec, size: m.graph.size };
    }
  } catch (_) {}
  // a local build without the build script
  return { wasm: GRAPH ? "kro-graph.wasm" : "kro.wasm", exec: "wasm_exec.js", size: 0, unversioned: true };
}

async function openCache() {
  try {
    return await caches.open(CACHE);
  } catch (_) {
    return null; // no Cache Storage (e.g. some private modes): plain HTTP caching
  }
}

// Downloads the engine, reporting progress, and returns it as a Response.
async function download(m) {
  const res = await fetch(m.wasm);
  if (!res.ok) throw new Error(m.wasm + ": HTTP " + res.status);
  const reader = res.body.getReader();
  const chunks = [];
  let got = 0, last = 0;
  for (;;) {
    const { done, value } = await reader.read();
    if (done) break;
    chunks.push(value);
    got += value.length;
    if (got - last > 256 * 1024) {
      last = got;
      postMessage({ type: "progress", bytes: got, total: m.size || 0 });
    }
  }
  return new Response(new Blob(chunks, { type: "application/wasm" }), {
    headers: { "Content-Type": "application/wasm" },
  });
}

async function instantiate(res, importObject) {
  try {
    return await WebAssembly.instantiateStreaming(res.clone(), importObject);
  } catch (err) {
    // e.g. a server without the application/wasm content type
    return await WebAssembly.instantiate(await res.arrayBuffer(), importObject);
  }
}

async function load() {
  const m = await manifest();
  importScripts(m.exec);

  const cache = m.unversioned ? null : await openCache();
  let res = cache && (await cache.match(m.wasm));
  const fromCache = !!res;
  if (!res) {
    postMessage({ type: "progress", bytes: 0, total: m.size || 0 });
    res = await download(m);
    if (cache) {
      try {
        await cache.put(m.wasm, res.clone());
        // drop earlier versions of this engine, keeping the other engine
        for (const req of await cache.keys()) {
          if (FAMILY.test(req.url) && !req.url.endsWith("/" + m.wasm)) await cache.delete(req);
        }
        // re-read from the cache so the browser can tie compiled code to it
        res = (await cache.match(m.wasm)) || res;
      } catch (_) {
        // quota or private mode: run without keeping a copy
      }
    }
  }
  postMessage({ type: "compiling", fromCache });

  const go = new Go();
  const ready = new Promise((r) => (self.onKroReady = r));
  const t0 = performance.now();
  const { instance } = await instantiate(res, go.importObject);
  const compileMs = Math.round(performance.now() - t0);
  go.run(instance);
  await ready;
  postMessage({
    type: "ready",
    fromCache,
    compileMs,
    versions: JSON.parse(self.kroVersion()),
    functions: GRAPH ? null : JSON.parse(self.kroFunctions()),
  });
}

self.onmessage = (e) => {
  const { id } = e.data;
  let out;
  try {
    out = GRAPH
      ? JSON.parse(self.kroRender(e.data.docs, JSON.stringify(e.data.options || {})))
      : JSON.parse(self.kroEval(e.data.input, e.data.vars, e.data.context));
  } catch (err) {
    out = { ok: false, stage: GRAPH ? "compile" : "eval", error: String(err) };
  }
  postMessage({ type: "result", id, result: out });
};

load().catch((err) => postMessage({ type: "error", error: String((err && err.message) || err) }));

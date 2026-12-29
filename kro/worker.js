// Runs kro's CEL environment (compiled to WebAssembly) off the main thread,
// so a runaway expression can be stopped by terminating the worker.
importScripts("wasm_exec.js");

async function load() {
  const res = await fetch("kro.wasm");
  if (!res.ok) throw new Error("kro.wasm: HTTP " + res.status);
  // Count bytes as they arrive for the loading indicator.
  const reader = res.body.getReader();
  const chunks = [];
  let got = 0, last = 0;
  for (;;) {
    const { done, value } = await reader.read();
    if (done) break;
    chunks.push(value);
    got += value.length;
    if (got - last > 256 * 1024) { last = got; postMessage({ type: "progress", bytes: got }); }
  }
  const buf = new Uint8Array(got);
  let off = 0;
  for (const c of chunks) { buf.set(c, off); off += c.length; }

  const go = new Go();
  const ready = new Promise((r) => (self.onKroReady = r));
  const { instance } = await WebAssembly.instantiate(buf, go.importObject);
  go.run(instance);
  await ready;
  postMessage({
    type: "ready",
    versions: JSON.parse(self.kroVersion()),
    functions: JSON.parse(self.kroFunctions()),
  });
}

self.onmessage = (e) => {
  const { id, input, vars, context } = e.data;
  let out;
  try {
    out = JSON.parse(self.kroEval(input, vars, context));
  } catch (err) {
    out = { ok: false, stage: "eval", error: String(err) };
  }
  postMessage({ type: "result", id, result: out });
};

load().catch((err) => postMessage({ type: "error", error: String(err && err.message || err) }));

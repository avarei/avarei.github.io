#!/usr/bin/env bash
# Builds the playground's engines into kro/: the CEL engine (kro.*.wasm) and
# the graph engine (kro-graph.*.wasm), which is about twice the size and so
# is loaded only when the page renders a graph.
#
# The engine and Go's JS glue are named by their content hash and listed in
# engine.json. The page caches the engine in Cache Storage under that name, so
# visitors download it once per engine version instead of after every deploy
# of the site (GitHub Pages only sends max-age=600, with a new ETag each
# deploy).
set -euo pipefail
cd "$(dirname "$0")"
out=..

# Docs for kro's CEL libraries, generated from the kro source in go.mod.
# Runs natively, so GOOS/GOARCH must not be set for this step.
GOOS= GOARCH= go run ./gendocs -o kro_docs.json

GOOS=js GOARCH=wasm go build -trimpath -ldflags="-s -w" -o "$out/kro.wasm.tmp" .
# kro stamps its version on every resource it manages (kro.run/kro-version);
# set it as kro's own release build does.
kro_version=$(go list -m -f '{{.Version}}' github.com/kubernetes-sigs/kro)
GOOS=js GOARCH=wasm go build -trimpath \
  -ldflags="-s -w -X sigs.k8s.io/release-utils/version.gitVersion=$kro_version" \
  -o "$out/kro-graph.wasm.tmp" ./graph
cp "$(go env GOROOT)/lib/wasm/wasm_exec.js" "$out/wasm_exec.js.tmp"

hash() { { sha256sum "$@" 2>/dev/null || shasum -a 256 "$@"; } | cut -c1-16; }
wasm="kro.$(hash "$out/kro.wasm.tmp").wasm"
graph="kro-graph.$(hash "$out/kro-graph.wasm.tmp").wasm"
# The glue must match the Go version that built the engines, so it is
# versioned together with them.
exec="wasm_exec.$(cat "$out/kro.wasm.tmp" "$out/kro-graph.wasm.tmp" "$out/wasm_exec.js.tmp" | hash -).js"

rm -f "$out"/kro.*.wasm "$out"/kro-graph.*.wasm "$out"/wasm_exec.*.js "$out/kro.wasm" "$out/wasm_exec.js"
mv "$out/kro.wasm.tmp" "$out/$wasm"
mv "$out/kro-graph.wasm.tmp" "$out/$graph"
mv "$out/wasm_exec.js.tmp" "$out/$exec"
size=$(wc -c < "$out/$wasm" | tr -d ' ')
gsize=$(wc -c < "$out/$graph" | tr -d ' ')
printf '{"wasm":"%s","exec":"%s","size":%s,"graph":{"wasm":"%s","size":%s}}\n' \
  "$wasm" "$exec" "$size" "$graph" "$gsize" > "$out/engine.json"
echo "built $wasm ($size bytes), $graph ($gsize bytes), $exec"

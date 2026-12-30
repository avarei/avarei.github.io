//go:build js && wasm

// Command graph exposes kro's graph engine to the browser: it renders a
// ResourceGraphDefinition instance or a Graph the way kro's controller would,
// against an in-memory cluster (see package sim).
//
// It is a separate engine from the CEL playground's, about twice its size,
// so the page loads it only when a graph is rendered.
//
// JS API (installed on globalThis):
//
//	kroRender(documentsYAML: string, optionsJSON: string) -> string (JSON)
//	kroVersion() -> string
package main

import (
	"encoding/json"
	"runtime/debug"
	"syscall/js"

	"github.com/kubernetes-sigs/kro/pkg/features"

	"github.com/avarei/avarei.github.io/kro/wasm/sim"
)

func main() {
	// Same gate as the CEL engine, so omit() behaves the same in both.
	_ = features.FeatureGate.Set(string(features.CELOmitFunction) + "=true")

	js.Global().Set("kroRender", js.FuncOf(func(_ js.Value, args []js.Value) any {
		if len(args) < 1 {
			return toJSON(sim.Result{Stage: "input", Error: "kroRender(documents, options) needs the documents"})
		}
		var opts sim.Options
		if len(args) > 1 && args[1].Type() == js.TypeString && args[1].String() != "" {
			if err := json.Unmarshal([]byte(args[1].String()), &opts); err != nil {
				return toJSON(sim.Result{Stage: "input", Error: "options: " + err.Error()})
			}
		}
		return toJSON(sim.Render(args[0].String(), opts))
	}))
	js.Global().Set("kroVersion", js.FuncOf(func(js.Value, []js.Value) any {
		out := map[string]string{}
		if bi, ok := debug.ReadBuildInfo(); ok {
			out["go"] = bi.GoVersion
			for _, d := range bi.Deps {
				switch d.Path {
				case "github.com/kubernetes-sigs/kro", "github.com/google/cel-go", "k8s.io/apiserver":
					out[d.Path] = d.Version
				}
			}
		}
		return toJSON(out)
	}))
	if cb := js.Global().Get("onKroReady"); cb.Type() == js.TypeFunction {
		cb.Invoke()
	}
	select {}
}

func toJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		b, _ = json.Marshal(sim.Result{Stage: "input", Error: err.Error()})
	}
	return string(b)
}

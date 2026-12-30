//go:build js && wasm

// Command wasm exposes kro's CEL environment to the browser.
//
// It builds the exact environment kro uses for ResourceGraphDefinitions
// (krocel.DefaultEnvironment: cel-go + Kubernetes CEL libraries + kro's own
// libraries) and evaluates expressions against user-supplied variables.
//
// JS API (installed on globalThis):
//
//	kroEval(input: string, varsYAML: string, context: string) -> string (JSON)
//	kroFunctions() -> string (JSON)
//	kroVersion() -> string
package main

import (
	"bytes"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"runtime/debug"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall/js"
	"time"

	"github.com/google/cel-go/cel"
	"github.com/google/cel-go/common/types"
	"github.com/google/cel-go/common/types/ref"
	"sigs.k8s.io/yaml"

	krocel "github.com/kubernetes-sigs/kro/pkg/cel"
	"github.com/kubernetes-sigs/kro/pkg/cel/conversion"
	"github.com/kubernetes-sigs/kro/pkg/cel/library"
	"github.com/kubernetes-sigs/kro/pkg/cel/sentinels"
	"github.com/kubernetes-sigs/kro/pkg/features"
)

// kroDocs documents kro's own CEL libraries. It is generated from the kro
// module's source by ./gendocs (see go:generate below), so it follows the kro
// version in go.mod.
//
//go:generate go run ./gendocs -o kro_docs.json
//go:embed kro_docs.json
var kroDocs []byte

type result struct {
	OK bool `json:"ok"`
	// Stage at which evaluation failed: input, vars, compile, eval, convert.
	Stage string `json:"stage,omitempty"`
	Error string `json:"error,omitempty"`

	// Kind of input: "expression" (raw CEL), "standalone" (${...}) or "template".
	Kind string `json:"kind,omitempty"`
	// Compiled is the CEL kro actually compiles (differs for templates).
	Compiled string `json:"compiled,omitempty"`

	CheckedType string `json:"checkedType,omitempty"`
	ResultType  string `json:"resultType,omitempty"`
	Result      any    `json:"result,omitempty"`
	HasResult   bool   `json:"hasResult"`
	Omitted     bool   `json:"omitted,omitempty"`
	Cost        uint64 `json:"cost"`
	DurationUS  int64  `json:"durationUs"`

	Warnings []string `json:"warnings,omitempty"`
	// Vars lists the declared variable names, for the variables panel.
	Vars []string `json:"vars"`
}

func main() {
	// Let omit() behave as it does on a cluster with the alpha gate on.
	_ = features.FeatureGate.Set(string(features.CELOmitFunction) + "=true")

	js.Global().Set("kroEval", js.FuncOf(func(_ js.Value, args []js.Value) any {
		if len(args) < 2 {
			return toJSON(result{Stage: "input", Error: "kroEval(input, varsYAML, context) needs at least 2 arguments"})
		}
		ctx := ""
		if len(args) > 2 {
			ctx = args[2].String()
		}
		return toJSON(evaluate(args[0].String(), args[1].String(), ctx))
	}))
	js.Global().Set("kroFunctions", js.FuncOf(func(js.Value, []js.Value) any {
		return listFunctions()
	}))
	js.Global().Set("kroVersion", js.FuncOf(func(js.Value, []js.Value) any {
		return moduleVersions()
	}))
	if cb := js.Global().Get("onKroReady"); cb.Type() == js.TypeFunction {
		cb.Invoke()
	}
	select {}
}

func toJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		b, _ = json.Marshal(result{Stage: "convert", Error: err.Error()})
	}
	return string(b)
}

func evaluate(input, varsYAML, context string) (res result) {
	defer func() {
		if r := recover(); r != nil {
			res = result{Stage: "eval", Error: fmt.Sprintf("panic: %v", r)}
		}
	}()

	// 1. Variables: a YAML (or JSON) mapping; every top-level key becomes a
	// dyn variable, the way kro declares resource ids it has no schema for.
	// sigs.k8s.io/yaml is what Kubernetes tooling uses to read manifests, so
	// numbers, booleans and strings decode as they would from a kubectl apply.
	vars := map[string]any{}
	if strings.TrimSpace(varsYAML) != "" {
		js, err := yaml.YAMLToJSON([]byte(varsYAML))
		if err != nil {
			msg := "variables are not valid YAML: " + strings.TrimPrefix(err.Error(), "error converting YAML to JSON: ")
			if strings.Contains(varsYAML, "\t") {
				msg += " (YAML does not allow tabs for indentation)"
			}
			return result{Stage: "vars", Error: msg}
		}
		dec := json.NewDecoder(bytes.NewReader(js))
		dec.UseNumber()
		var raw any
		if err := dec.Decode(&raw); err != nil {
			return result{Stage: "vars", Error: "variables: " + err.Error()}
		}
		if raw != nil {
			m, ok := raw.(map[string]any)
			if !ok {
				return result{Stage: "vars", Error: "variables must be a mapping whose keys are variable names, e.g.\nschema:\n  spec:\n    replicas: 3"}
			}
			for k, v := range m {
				vars[k] = normalizeNumbers(v)
			}
		}
	}
	names := make([]string, 0, len(vars))
	for k := range vars {
		if k == library.RuntimeVarName {
			return result{Stage: "vars", Error: "\"runtime\" is reserved: kro injects it for runtime.newCondition / runtime.condition"}
		}
		names = append(names, k)
	}
	sort.Strings(names)
	res.Vars = names

	// 2. Input: a kro field value. ${expr} alone is a standalone expression,
	// text with ${...} parts is a string template, anything else is raw CEL.
	// Surrounding whitespace is not part of the value: YAML drops it from a
	// plain scalar, so `field: ${x}` never reaches kro with a trailing newline.
	// Without this, "${x}\n" would turn into the string template x + "\n".
	input = strings.TrimSpace(input)
	res.Kind = "expression"
	expr := input
	if strings.Contains(input, exprStart) {
		matches, err := extractExpressions(input)
		if err != nil {
			return result{Stage: "input", Error: err.Error()}
		}
		switch {
		case len(matches) == 1 && matches[0].start == 0 && matches[0].end == len(input):
			res.Kind = "standalone"
			expr = matches[0].expr
		case len(matches) > 0:
			res.Kind = "template"
			expr = buildStringTemplate(input, matches)
			res.Compiled = expr
		}
	}
	if strings.TrimSpace(expr) == "" {
		return result{Stage: "input", Kind: res.Kind, Error: "empty expression"}
	}

	// 3. Compile in kro's environment.
	env, err := krocel.DefaultEnvironment(krocel.WithResourceIDs(names))
	if err != nil {
		return result{Stage: "compile", Kind: res.Kind, Error: "building environment: " + err.Error()}
	}
	ast, iss := env.Compile(expr)
	if iss != nil && iss.Err() != nil {
		res.Stage, res.Error = "compile", iss.Err().Error()
		return res
	}
	res.CheckedType = typeName(ast.OutputType())
	res.Warnings = append(res.Warnings, contextWarnings(context, res.Kind, expr, ast.OutputType())...)

	opts := append(krocel.DefaultProgramOptions(), cel.EvalOptions(cel.OptTrackCost))
	prg, err := env.Program(ast, opts...)
	if err != nil {
		res.Stage, res.Error = "compile", err.Error()
		return res
	}

	// 4. Evaluate. kro injects the runtime singleton for status conditions.
	act := make(map[string]any, len(vars)+1)
	for k, v := range vars {
		act[k] = v
	}
	act[library.RuntimeVarName] = library.RuntimeSingleton

	start := time.Now()
	out, det, err := prg.Eval(act)
	res.DurationUS = time.Since(start).Microseconds()
	if det != nil && det.ActualCost() != nil {
		res.Cost = *det.ActualCost()
	}
	if err != nil {
		res.Stage, res.Error = "eval", err.Error()
		return res
	}
	res.ResultType = typeNameVal(out.Type())

	// kro reads Conditions in the status.conditions block directly instead of
	// converting them to native values.
	if c, ok := out.Value().(*library.Condition); ok {
		res.Result = map[string]any{"type": c.ConditionType, "status": c.Status, "reason": c.Reason, "message": c.Message}
		res.HasResult, res.OK = true, true
		if context != "status" {
			res.Warnings = append(res.Warnings, "Condition values are only usable as entries of the schema's status.conditions")
		}
		return res
	}

	// 5. Convert exactly like krocel.Expression.Eval does.
	native, err := conversion.GoNativeType(out)
	if err != nil {
		res.Stage, res.Error = "convert", err.Error()
		return res
	}
	if sentinels.IsOmit(native) {
		res.OK, res.Omitted = true, true
		if res.Kind == "template" {
			res.Warnings = append(res.Warnings, "omit() is not allowed in string templates")
		}
		return res
	}
	if _, err := conversion.EnsureJSONSafe(native); err != nil {
		res.Warnings = append(res.Warnings, "kro would reject this value in a resource template or status field: "+err.Error())
	}
	res.Result, res.HasResult, res.OK = displayable(native), true, true
	return res
}

func contextWarnings(context, kind, expr string, t *cel.Type) []string {
	var w []string
	usesOmit := strings.Contains(expr, "omit(")
	usesRuntime := strings.Contains(expr, "runtime.")
	switch context {
	case "includeWhen", "readyWhen":
		if !conversion.IsBoolOrOptionalBool(t) && t.Kind() != types.DynKind {
			w = append(w, fmt.Sprintf("%s expressions must return bool, this returns %s", context, typeName(t)))
		}
		if kind == "template" {
			w = append(w, context+" entries must be a single ${...} expression")
		}
		if usesOmit {
			w = append(w, "omit() is not allowed in "+context)
		}
	case "forEach":
		if t.Kind() != types.ListKind && t.Kind() != types.DynKind {
			w = append(w, "forEach expressions must return a list, this returns "+typeName(t))
		}
		if usesOmit {
			w = append(w, "omit() is not allowed in forEach")
		}
	case "field":
		if kind == "template" && usesOmit {
			w = append(w, "omit() is only valid in standalone ${...} field expressions")
		}
	}
	if context != "status" && usesRuntime {
		w = append(w, "kro only allows the runtime variable in the schema's status.conditions block")
	}
	return w
}

// normalizeNumbers turns json.Number into int64 when it is integral (as
// Kubernetes unstructured decoding does) and float64 otherwise.
func normalizeNumbers(v any) any {
	switch x := v.(type) {
	case json.Number:
		if i, err := strconv.ParseInt(string(x), 10, 64); err == nil {
			return i
		}
		f, _ := x.Float64()
		return f
	case map[string]any:
		for k, e := range x {
			x[k] = normalizeNumbers(e)
		}
		return x
	case []any:
		for i, e := range x {
			x[i] = normalizeNumbers(e)
		}
		return x
	}
	return v
}

// displayable makes the native value JSON-encodable for the UI; bytes are
// rendered as a tagged object so the page can show them as base64 and hex.
func displayable(v any) any {
	switch x := v.(type) {
	case []byte:
		return map[string]any{"$bytes": base64.StdEncoding.EncodeToString(x)}
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			out[k] = displayable(e)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = displayable(e)
		}
		return out
	case sentinels.Omit:
		return map[string]any{"$omit": true}
	case uint64:
		return map[string]any{"$uint": strconv.FormatUint(x, 10)}
	case ref.Val:
		return fmt.Sprint(x.Value())
	}
	return v
}

func typeName(t *cel.Type) string {
	if t == nil {
		return ""
	}
	return t.String()
}

func typeNameVal(t ref.Type) string {
	if t == nil {
		return ""
	}
	return t.TypeName()
}

type overloadInfo struct {
	Signature string `json:"signature"`
	Member    bool   `json:"member"`
}

type functionInfo struct {
	Name      string         `json:"name"`
	Overloads []overloadInfo `json:"overloads"`
}

func listFunctions() string {
	env, err := krocel.DefaultEnvironment()
	if err != nil {
		return toJSON(map[string]string{"error": err.Error()})
	}
	var fns []functionInfo
	for name, decl := range env.Functions() {
		fi := functionInfo{Name: name}
		for _, o := range decl.OverloadDecls() {
			args := o.ArgTypes()
			parts := make([]string, 0, len(args))
			for _, a := range args {
				parts = append(parts, a.String())
			}
			var sig string
			if o.IsMemberFunction() && len(parts) > 0 {
				sig = fmt.Sprintf("%s.%s(%s) -> %s", parts[0], name, strings.Join(parts[1:], ", "), o.ResultType())
			} else {
				sig = fmt.Sprintf("%s(%s) -> %s", name, strings.Join(parts, ", "), o.ResultType())
			}
			fi.Overloads = append(fi.Overloads, overloadInfo{Signature: sig, Member: o.IsMemberFunction()})
		}
		slices.SortFunc(fi.Overloads, func(a, b overloadInfo) int { return strings.Compare(a.Signature, b.Signature) })
		fns = append(fns, fi)
	}
	slices.SortFunc(fns, func(a, b functionInfo) int { return strings.Compare(a.Name, b.Name) })

	var macros []string
	for _, m := range env.Macros() {
		macros = append(macros, m.Function())
	}
	slices.Sort(macros)
	macros = slices.Compact(macros)
	return toJSON(map[string]any{"functions": fns, "macros": macros, "kro": json.RawMessage(kroDocs)})
}

func moduleVersions() string {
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
}

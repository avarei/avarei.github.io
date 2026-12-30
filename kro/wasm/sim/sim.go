// Package sim renders a ResourceGraphDefinition instance or a Graph the way
// kro's controller would, against an in-memory cluster.
//
// It runs kro's own pipeline end to end:
//
//   - RGD: graph.Builder validates the RGD and synthesizes the instance CRD
//     (as the RGD controller does); the instance is defaulted, pruned and
//     validated against that CRD (as the API server does); then
//     rgdadapter.BuildRuntimeForInstance compiles it and executor.Simple
//     applies it (as the instance controller does).
//   - Graph: compiler.Compile and executor.Simple (as the Graph controller does).
//
// The executor writes through controller-runtime's fake client, which
// implements server-side apply, so what comes back is what kro would have
// written: namespace defaulting, kro's labels and annotations, patches, the
// instance status writeback. Other documents in the input are objects that
// already exist in the cluster: refs read them, and an existing object with a
// status lets readyWhen see that status.
package sim

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strings"
	"time"

	apiextensions "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
	extv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	structuralschema "k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	structuraldefaulting "k8s.io/apiextensions-apiserver/pkg/apiserver/schema/defaulting"
	structuralpruning "k8s.io/apiextensions-apiserver/pkg/apiserver/schema/pruning"
	apivalidation "k8s.io/apiextensions-apiserver/pkg/apiserver/validation"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	k8sschema "k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/managedfields"
	k8syaml "k8s.io/apimachinery/pkg/util/yaml"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/kubernetes-sigs/kro/api/v1alpha1"
	"github.com/kubernetes-sigs/kro/pkg/controller/instance/applyset"
	"github.com/kubernetes-sigs/kro/pkg/graph"
	"github.com/kubernetes-sigs/kro/pkg/graphengine/compiler"
	"github.com/kubernetes-sigs/kro/pkg/graphengine/executor"
	"github.com/kubernetes-sigs/kro/pkg/graphengine/rgdadapter"
	geruntime "github.com/kubernetes-sigs/kro/pkg/graphengine/runtime"
	"github.com/kubernetes-sigs/kro/pkg/graphengine/watchrouter"
	"github.com/kubernetes-sigs/kro/pkg/metadata"
)

// The kro controller's defaults (cmd/controller flags).
const (
	maxCollectionSize          = 1000
	maxCollectionDimensionSize = 10
)

// Options tune a render.
type Options struct {
	// Target picks the RGD or Graph to render by name when the input has
	// several. Empty means the first one.
	Target string `json:"target"`
	// Instance picks the RGD instance by name when the input has several.
	Instance string `json:"instance"`
	// NoGate applies dependents without waiting for readyWhen, as if every
	// resource were already ready, to see the whole graph at once.
	NoGate bool `json:"noGate"`
}

// Result is the outcome of a render, shaped for the page.
type Result struct {
	OK bool `json:"ok"`
	// Stage at which the render failed: input, rgd, instance, compile.
	Stage string `json:"stage,omitempty"`
	Error string `json:"error,omitempty"`

	// Mode is "rgd" or "graph".
	Mode    string   `json:"mode,omitempty"`
	Target  string   `json:"target,omitempty"`
	Targets []Target `json:"targets"`

	// Instance is the instance as the API server stored it (defaulted,
	// pruned), with the status kro wrote back. Nil for a Graph.
	Instance     map[string]any `json:"instance,omitempty"`
	InstanceName string         `json:"instanceName,omitempty"`
	Instances    []string       `json:"instances,omitempty"`
	// CRD is the instance CRD the RGD controller would install.
	CRD map[string]any `json:"crd,omitempty"`

	Nodes []NodeResult `json:"nodes"`
	Edges []Edge       `json:"edges"`

	// State summarizes the reconcile: Ready, Waiting or Error, as kro would
	// report it on the instance or Graph.
	State   string `json:"state,omitempty"`
	Message string `json:"message,omitempty"`

	Cluster    []string `json:"cluster,omitempty"`
	Warnings   []string `json:"warnings,omitempty"`
	DurationUS int64    `json:"durationUs"`
}

// Target is an RGD or Graph found in the input.
type Target struct {
	Kind string `json:"kind"`
	Name string `json:"name"`
}

// Edge is a dependency: To reads From.
type Edge struct {
	From string `json:"from"`
	To   string `json:"to"`
	// Soft edges carry no ordering (kro's status writeback reads but does
	// not wait).
	Soft bool `json:"soft,omitempty"`
}

// NodeResult is one node of the graph after the reconcile.
type NodeResult struct {
	ID string `json:"id"`
	// Kind is template, ref, def, patch or graph.
	Kind string `json:"kind"`
	// State: applied, ready, waiting, ignored, blocked, pending, error, read,
	// computed or patched.
	State   string `json:"state"`
	Message string `json:"message,omitempty"`
	// Synthetic marks nodes kro adds itself (the schema and the status
	// writeback of an RGD).
	Synthetic  bool     `json:"synthetic,omitempty"`
	Collection bool     `json:"collection,omitempty"`
	GVK        string   `json:"gvk,omitempty"`
	Namespaced bool     `json:"namespaced,omitempty"`
	Deps       []string `json:"deps,omitempty"`
	ReadyWhen  []string `json:"readyWhen,omitempty"`
	// IncludeWhen and ForEach are the node's own expressions.
	IncludeWhen []string `json:"includeWhen,omitempty"`
	ForEach     []string `json:"forEach,omitempty"`
	// Objects are what kro applied (template), read (ref), computed (def)
	// or contributed (patch).
	Objects []map[string]any `json:"objects,omitempty"`
}

// Render renders the input YAML stream.
func Render(input string, opts Options) (res Result) {
	start := time.Now()
	defer func() {
		if r := recover(); r != nil {
			res = Result{Stage: "compile", Error: fmt.Sprintf("panic: %v", r), Targets: res.Targets}
		}
		res.DurationUS = time.Since(start).Microseconds()
		if res.Targets == nil {
			res.Targets = []Target{}
		}
		if res.Nodes == nil {
			res.Nodes = []NodeResult{}
		}
		if res.Edges == nil {
			res.Edges = []Edge{}
		}
	}()

	docs, err := decodeDocuments(input)
	if err != nil {
		return Result{Stage: "input", Error: err.Error()}
	}

	var rgds []*v1alpha1.ResourceGraphDefinition
	var graphs []*v1alpha1.Graph
	var others []*unstructured.Unstructured
	for _, d := range docs {
		gvk := d.GroupVersionKind()
		switch {
		case gvk.Group == v1alpha1.KRODomainName && gvk.Kind == "ResourceGraphDefinition":
			rgd := &v1alpha1.ResourceGraphDefinition{}
			if err := fromUnstructuredStrict(d, rgd); err != nil {
				return Result{Stage: "input", Error: fmt.Sprintf("ResourceGraphDefinition %q: %v", d.GetName(), err)}
			}
			rgds = append(rgds, rgd)
			res.Targets = append(res.Targets, Target{Kind: "ResourceGraphDefinition", Name: rgd.Name})
		case gvk.Group == v1alpha1.KRODomainName && gvk.Kind == "Graph":
			g := &v1alpha1.Graph{}
			if err := fromUnstructuredStrict(d, g); err != nil {
				return Result{Stage: "input", Error: fmt.Sprintf("Graph %q: %v", d.GetName(), err)}
			}
			graphs = append(graphs, g)
			res.Targets = append(res.Targets, Target{Kind: "Graph", Name: g.Name})
		default:
			others = append(others, d)
		}
	}
	if len(res.Targets) == 0 {
		res.Stage = "input"
		res.Error = "no ResourceGraphDefinition or Graph (apiVersion: kro.run/v1alpha1) in the input"
		return res
	}

	target := res.Targets[0]
	if opts.Target != "" {
		for _, t := range res.Targets {
			if t.Name == opts.Target {
				target = t
				break
			}
		}
	}
	res.Target = target.Name

	cl := newCluster()
	// Other RGDs in the input make their instance kinds known, so a graph
	// can reference instances of another RGD.
	for _, rgd := range rgds {
		if s := rgd.Spec.Schema; s != nil && s.Kind != "" && s.APIVersion != "" {
			cl.addKind(instanceGVK(rgd), guessPlural(s.Kind), s.Scope != v1alpha1.ResourceScopeCluster)
		}
	}
	for _, d := range others {
		if d.GroupVersionKind().GroupKind() == (k8sschema.GroupKind{Group: "apiextensions.k8s.io", Kind: "CustomResourceDefinition"}) {
			crd := &extv1.CustomResourceDefinition{}
			if err := runtime.DefaultUnstructuredConverter.FromUnstructured(d.Object, crd); err != nil {
				res.Warnings = append(res.Warnings, fmt.Sprintf("CustomResourceDefinition %q: %v", d.GetName(), err))
				continue
			}
			if err := cl.addCRD(crd); err != nil {
				res.Warnings = append(res.Warnings, err.Error())
			}
		}
	}

	if target.Kind == "Graph" {
		var g *v1alpha1.Graph
		for _, x := range graphs {
			if x.Name == target.Name {
				g = x
				break
			}
		}
		renderGraph(&res, cl, g, others)
	} else {
		var rgd *v1alpha1.ResourceGraphDefinition
		for _, x := range rgds {
			if x.Name == target.Name {
				rgd = x
				break
			}
		}
		renderRGD(&res, cl, rgd, others, opts)
	}
	if g := cl.guessedKinds(); len(g) > 0 {
		res.Warnings = append(res.Warnings, "No CRD in the input for "+strings.Join(g, ", ")+
			": assumed namespaced, and CEL sees its fields as dyn. Add the CRD as another document to type check it.")
	}
	return res
}

func renderRGD(res *Result, cl *cluster, rgd *v1alpha1.ResourceGraphDefinition, others []*unstructured.Unstructured, opts Options) {
	instanceName := opts.Instance
	res.Mode = "rgd"

	// 1. The RGD controller: validate and synthesize the instance CRD.
	builder, err := graph.NewBuilder(nil, nil, graph.WithSchemaResolver(cl), graph.WithRESTMapper(cl))
	if err != nil {
		res.Stage, res.Error = "rgd", err.Error()
		return
	}
	processed, err := builder.NewResourceGraphDefinition(rgd, graph.Config{
		MaxCollectionSize:          maxCollectionSize,
		MaxCollectionDimensionSize: maxCollectionDimensionSize,
	})
	if err != nil {
		res.Stage, res.Error = "rgd", err.Error()
		return
	}
	crd := processed.CRD
	if u, err := runtime.DefaultUnstructuredConverter.ToUnstructured(crd); err == nil {
		u["apiVersion"], u["kind"] = "apiextensions.k8s.io/v1", "CustomResourceDefinition"
		delete(u, "status")
		res.CRD = u
	}

	// 2. The instance, as the API server would store it.
	gvk := instanceGVK(rgd)
	namespaced := crd.Spec.Scope != extv1.ClusterScoped
	cl.addKind(gvk, crd.Spec.Names.Plural, namespaced)

	var candidates, rest []*unstructured.Unstructured
	for _, d := range others {
		if d.GroupVersionKind().GroupKind() == gvk.GroupKind() {
			candidates = append(candidates, d)
		} else {
			rest = append(rest, d)
		}
	}
	for _, c := range candidates {
		res.Instances = append(res.Instances, c.GetName())
	}
	var inst *unstructured.Unstructured
	for _, c := range candidates {
		if instanceName == "" || c.GetName() == instanceName {
			inst = c
			break
		}
	}
	if inst == nil && len(candidates) > 0 {
		inst = candidates[0]
	}
	// Other instances of this kind still exist in the cluster.
	for _, c := range candidates {
		if c != inst {
			rest = append(rest, c)
		}
	}
	if inst == nil {
		inst = &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": gvk.GroupVersion().String(),
			"kind":       gvk.Kind,
			"metadata":   map[string]any{"name": "example"},
			"spec":       map[string]any{},
		}}
		res.Warnings = append(res.Warnings, fmt.Sprintf(
			"No %s in the input: rendering an instance named %q with only the schema's defaults. Add one as another document to set its spec.",
			gvk.Kind, "example"))
	} else {
		inst = inst.DeepCopy()
		if inst.GetAPIVersion() != gvk.GroupVersion().String() {
			res.Stage = "instance"
			res.Error = fmt.Sprintf("the %s instance has apiVersion %q, the RGD serves %q", gvk.Kind, inst.GetAPIVersion(), gvk.GroupVersion())
			return
		}
	}
	res.InstanceName = inst.GetName()
	if err := admitInstance(inst, crd, namespaced); err != nil {
		res.Stage, res.Error = "instance", err.Error()
		return
	}

	// 3. The instance controller: compile and apply.
	comp := compiler.NewCompilerWithDependencies(cl, cl)
	rt, _, err := rgdadapter.BuildRuntimeForInstance(rgd, inst, comp, geruntime.WithMaxCollectionSize(maxCollectionSize))
	if err != nil {
		res.Stage, res.Error = "compile", strings.TrimPrefix(err.Error(), "rgdadapter: ")
		return
	}

	c, err := newFakeClient(cl, append([]*unstructured.Unstructured{inst}, rest...), gvk)
	if err != nil {
		res.Stage, res.Error = "input", err.Error()
		return
	}
	exec := executor.NewSimple(c)
	exec.GateReadiness = !opts.NoGate
	// The RGD controller's child labeler (owned, kro-version)...
	exec.WithLabelInjector(func(obj *unstructured.Unstructured) {
		metadata.NewKROMetaLabeler().ApplyLabels(obj)
	})
	// ...and the instance controller's per-instance labels.
	instanceLabeler := metadata.NewInstanceLabeler(inst, namespaced)
	instanceAnnotations := metadata.InstanceIdentityAnnotations(inst)
	partOf := applyset.ID(inst)
	extra := func(obj *unstructured.Unstructured) {
		instanceLabeler.ApplyLabels(obj)
		if len(instanceAnnotations) > 0 {
			a := obj.GetAnnotations()
			if a == nil {
				a = map[string]string{}
			}
			for k, v := range instanceAnnotations {
				a[k] = v
			}
			obj.SetAnnotations(a)
		}
		metadata.NewNodeLabeler().ApplyLabels(obj)
		l := obj.GetLabels()
		if l == nil {
			l = map[string]string{}
		}
		l[applyset.ApplysetPartOfLabel] = partOf
		obj.SetLabels(l)
	}
	result, applyErr := exec.ApplyWithLabeler(context.Background(), rt, watchrouter.NoopWatcher{}, extra)

	collect(res, rt, c, result, applyErr, exec.GateReadiness)
	res.Cluster = describeCluster(rest)

	// The instance as stored, with the status kro wrote.
	got := &unstructured.Unstructured{}
	got.SetGroupVersionKind(gvk)
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(inst), got); err == nil {
		res.Instance = cleanObject(got.Object)
	} else {
		res.Instance = cleanObject(inst.Object)
	}
	if res.Instance != nil {
		status, _ := res.Instance["status"].(map[string]any)
		if status == nil {
			status = map[string]any{}
		}
		// kro's own status fields, which the controller (not the graph)
		// writes.
		status["state"] = map[string]string{"Ready": "ACTIVE", "Waiting": "IN_PROGRESS", "Error": "ERROR"}[res.State]
		res.Instance["status"] = status
	}
}

func renderGraph(res *Result, cl *cluster, g *v1alpha1.Graph, others []*unstructured.Unstructured) {
	res.Mode = "graph"
	if g.Namespace == "" {
		g.Namespace = "default"
	}
	if g.UID == "" {
		g.UID = stableUID("Graph/" + g.Namespace + "/" + g.Name)
	}
	comp := compiler.NewCompilerWithDependencies(cl, cl)
	prog, err := comp.Compile(g)
	if err != nil {
		res.Stage, res.Error = "compile", err.Error()
		return
	}
	rt := geruntime.New(prog, g, geruntime.WithMaxCollectionSize(maxCollectionSize))
	c, err := newFakeClient(cl, others, k8sschema.GroupVersionKind{})
	if err != nil {
		res.Stage, res.Error = "input", err.Error()
		return
	}
	exec := executor.NewSimple(c).WithConflictDetection(true)
	result, applyErr := exec.Apply(context.Background(), rt, watchrouter.NoopWatcher{})
	collect(res, rt, c, result, applyErr, exec.GateReadiness)
	res.Cluster = describeCluster(others)
}

// nodeOutcome decides a node's state after the walk, in the order the
// executor checks: dependency gating, inclusion, hard errors, rendering,
// readiness.
func nodeOutcome(n *geruntime.Node, rt *geruntime.Runtime, gate bool, ready map[string]bool, unresolved bool, nodeErrs map[string]string) (string, string) {
	id := n.ID()
	if gate {
		if dep, blocked := n.FirstUnreadyDep(ready); blocked {
			return "blocked", fmt.Sprintf("waits for %q to be ready", dep)
		}
	}
	ignored, err := n.IsIgnored()
	if err != nil {
		if geruntime.IsDataPending(err) {
			return "pending", "includeWhen: " + trimSentinels(err.Error())
		}
		return "error", trimSentinels(err.Error())
	}
	if ignored {
		return "ignored", ignoredReason(n, rt)
	}
	if msg, ok := nodeErrs[id]; ok && !isSoft(msg) {
		return "error", trimSentinels(msg)
	}
	if n.Kind() == compiler.NodeKindGraph {
		if msg, ok := nodeErrs[id]; ok {
			return "pending", trimSentinels(msg)
		}
		return "applied", ""
	}
	if unresolved {
		if _, err := n.Resolve(); err != nil {
			return "pending", trimSentinels(err.Error())
		}
		if msg, ok := nodeErrs[id]; ok {
			return "pending", trimSentinels(msg)
		}
		return "pending", "not resolved yet"
	}
	done := map[compiler.NodeKind]string{
		compiler.NodeKindTemplate: "applied",
		compiler.NodeKindRef:      "read",
		compiler.NodeKindDef:      "computed",
		compiler.NodeKindPatch:    "patched",
	}[n.Kind()]
	if n.Kind() == compiler.NodeKindPatch {
		return done, ""
	}
	if err := n.CheckReadiness(); err != nil {
		if errors.Is(err, geruntime.ErrWaitingForReadiness) || geruntime.IsDataPending(err) {
			return "waiting", trimSentinels(err.Error())
		}
		return "error", trimSentinels(err.Error())
	}
	if len(n.Spec().ReadyWhen) > 0 {
		return "ready", ""
	}
	return done, ""
}

func trimSentinels(msg string) string {
	for _, s := range []error{executor.ErrNotReady, geruntime.ErrDataPending, geruntime.ErrWaitingForReadiness} {
		msg = strings.ReplaceAll(msg, " ("+s.Error()+")", "")
		msg = strings.ReplaceAll(msg, ": "+s.Error(), "")
	}
	return strings.TrimSpace(msg)
}

// collect turns the executor's result into per-node results.
func collect(res *Result, rt *geruntime.Runtime, c client.Client, result executor.ApplyResult, applyErr error, gate bool) {
	nodeErrs := splitNodeErrors(applyErr)

	applied := map[string][]map[string]any{}
	for _, mr := range result.Applied {
		obj := &unstructured.Unstructured{}
		obj.SetAPIVersion(mr.APIVersion)
		obj.SetKind(mr.Kind)
		if err := c.Get(context.Background(), types.NamespacedName{Namespace: mr.Namespace, Name: mr.Name}, obj); err != nil {
			continue
		}
		applied[mr.NodeID] = append(applied[mr.NodeID], cleanObject(obj.Object))
	}
	unresolved := map[string]bool{}
	for _, id := range result.Unresolved {
		unresolved[id] = true
	}

	ready := map[string]bool{}
	for _, n := range rt.Nodes() {
		spec := n.Spec()
		id := n.ID()
		nr := NodeResult{
			ID:         id,
			Kind:       n.Kind().String(),
			Collection: n.IsCollection(),
			Namespaced: n.Namespaced(),
		}
		if spec.Object != nil && n.Kind() != compiler.NodeKindDef {
			nr.GVK = spec.Object.GroupVersionKind().String()
			if n.DynamicGVK() {
				nr.GVK = "decided at runtime"
			}
		}
		switch {
		case res.Mode == "rgd" && id == rgdadapter.SchemaNodeID:
			nr.Synthetic = true
		case res.Mode == "rgd" && id == rgdadapter.StatusPatchNodeID:
			nr.Synthetic = true
		}
		for _, e := range spec.ReadyWhen {
			nr.ReadyWhen = append(nr.ReadyWhen, e.UserExpression())
		}
		for _, e := range spec.IncludeWhen {
			nr.IncludeWhen = append(nr.IncludeWhen, e.UserExpression())
		}
		for _, f := range spec.ForEach {
			nr.ForEach = append(nr.ForEach, f.Name+": "+f.Expression.UserExpression())
		}
		for _, d := range spec.HardDepIDs() {
			nr.Deps = append(nr.Deps, d)
			res.Edges = append(res.Edges, Edge{From: d, To: id})
		}
		for _, d := range spec.SoftDepIDs() {
			nr.Deps = append(nr.Deps, d)
			res.Edges = append(res.Edges, Edge{From: d, To: id, Soft: true})
		}

		// Re-trace the executor's walk (executor.Simple.Apply) to learn each
		// node's outcome: the executor returns only the first soft error.
		// Every call here is side-effect free: inclusion is memoized, and
		// Resolve and CheckReadiness read the scope without writing it.
		nr.State, nr.Message = nodeOutcome(n, rt, gate, ready, unresolved[id], nodeErrs)
		if nr.State == "ready" || nr.State == "ignored" || nr.State == "applied" ||
			nr.State == "read" || nr.State == "computed" || nr.State == "patched" {
			ready[id] = true
		}

		switch n.Kind() {
		case compiler.NodeKindTemplate:
			nr.Objects = applied[id]
			if nr.Objects == nil && nr.State == "waiting" {
				nr.Objects = observedObjects(n)
			}
		case compiler.NodeKindRef, compiler.NodeKindDef:
			if !nr.Synthetic || id == rgdadapter.SchemaNodeID {
				nr.Objects = observedObjects(n)
			}
		case compiler.NodeKindPatch:
			if nr.State == "patched" {
				if objs, err := n.Resolve(); err == nil {
					for _, o := range objs {
						nr.Objects = append(nr.Objects, cleanObject(o.Object))
					}
				}
			}
		}
		if res.Mode == "rgd" && id == rgdadapter.SchemaNodeID {
			// The schema node is the instance itself; the page shows it
			// separately.
			nr.Objects = nil
		}
		res.Nodes = append(res.Nodes, nr)
	}

	// Subgraph children are reported with qualified ids (sub/child).
	for id, objs := range applied {
		if rt.Node(id) == nil {
			res.Nodes = append(res.Nodes, NodeResult{ID: id, Kind: "template", State: "applied", Objects: objs})
		}
	}

	var hard, soft []string
	for _, n := range res.Nodes {
		switch n.State {
		case "error":
			hard = append(hard, n.ID)
		case "waiting", "blocked", "pending":
			soft = append(soft, n.ID)
		}
	}
	switch {
	case len(hard) > 0:
		res.State = "Error"
		res.Message = "failed: " + strings.Join(hard, ", ")
	case len(soft) > 0:
		res.State = "Waiting"
		res.Message = "waiting on " + strings.Join(soft, ", ")
	default:
		res.State = "Ready"
		res.Message = "all resources reconciled"
	}
	res.OK = true
}

func observedObjects(n *geruntime.Node) []map[string]any {
	var out []map[string]any
	for _, o := range n.Observed() {
		out = append(out, cleanObject(o.Object))
	}
	return out
}

// ignoredReason explains why a node was skipped.
func ignoredReason(n *geruntime.Node, rt *geruntime.Runtime) string {
	for _, d := range n.Spec().HardDepIDs() {
		if dep := rt.Node(d); dep != nil {
			if ig, err := dep.IsIgnored(); err == nil && ig {
				return fmt.Sprintf("depends on %q, which is not included", d)
			}
		}
	}
	return "includeWhen is false"
}

var nodeErrRe = regexp.MustCompile(`^apply "([^"]+)"(?: \((?:ref|patch|subgraph)\))?: `)

// splitNodeErrors maps the executor's joined errors back to node ids.
func splitNodeErrors(err error) map[string]string {
	out := map[string]string{}
	if err == nil {
		return out
	}
	var errs []error
	if j, ok := err.(interface{ Unwrap() []error }); ok {
		errs = j.Unwrap()
	} else {
		errs = []error{err}
	}
	for _, e := range errs {
		msg := e.Error()
		m := nodeErrRe.FindStringSubmatch(msg)
		if m == nil {
			continue
		}
		if _, seen := out[m[1]]; !seen {
			out[m[1]] = msg[len(m[0]):]
		}
	}
	return out
}

func isSoft(msg string) bool {
	return strings.Contains(msg, executor.ErrNotReady.Error()) ||
		strings.Contains(msg, geruntime.ErrDataPending.Error()) ||
		strings.Contains(msg, geruntime.ErrWaitingForReadiness.Error())
}

// admitInstance does what the API server does to a new custom resource:
// prune unknown fields, apply defaults, validate, and fill in metadata.
func admitInstance(inst *unstructured.Unstructured, crd *extv1.CustomResourceDefinition, namespaced bool) error {
	if inst.GetName() == "" {
		return errors.New("the instance needs metadata.name")
	}
	if namespaced && inst.GetNamespace() == "" {
		inst.SetNamespace("default")
	}
	if !namespaced && inst.GetNamespace() != "" {
		return fmt.Errorf("%s is cluster-scoped, the instance must not set metadata.namespace", inst.GetKind())
	}
	var props *extv1.JSONSchemaProps
	for _, v := range crd.Spec.Versions {
		if v.Name == inst.GroupVersionKind().Version && v.Schema != nil {
			props = v.Schema.OpenAPIV3Schema
		}
	}
	if props != nil {
		internal := &apiextensions.JSONSchemaProps{}
		if err := extv1.Convert_v1_JSONSchemaProps_To_apiextensions_JSONSchemaProps(props, internal, nil); err != nil {
			return err
		}
		ss, err := structuralschema.NewStructural(internal)
		if err != nil {
			return fmt.Errorf("instance CRD schema: %w", err)
		}
		structuralpruning.Prune(inst.Object, ss, true)
		structuraldefaulting.Default(inst.Object, ss)
		validator, _, err := apivalidation.NewSchemaValidator(internal)
		if err != nil {
			return fmt.Errorf("instance CRD schema: %w", err)
		}
		if errs := apivalidation.ValidateCustomResource(nil, inst.Object, validator); len(errs) > 0 {
			var msgs []string
			for _, e := range errs {
				msgs = append(msgs, e.Error())
			}
			return fmt.Errorf("the API server would reject this %s:\n%s", inst.GetKind(), strings.Join(msgs, "\n"))
		}
	}
	if inst.GetUID() == "" {
		inst.SetUID(stableUID(inst.GetKind() + "/" + inst.GetNamespace() + "/" + inst.GetName()))
	}
	if inst.GetGeneration() == 0 {
		inst.SetGeneration(1)
	}
	return nil
}

// newFakeClient builds the in-memory cluster, seeded with objs.
func newFakeClient(cl *cluster, objs []*unstructured.Unstructured, statusKinds ...k8sschema.GroupVersionKind) (client.Client, error) {
	b := fake.NewClientBuilder().
		WithScheme(runtime.NewScheme()).
		WithRESTMapper(cl).
		WithTypeConverters(managedfields.NewDeducedTypeConverter())

	seen := map[string]bool{}
	var status []client.Object
	addStatus := func(gvk k8sschema.GroupVersionKind) {
		if gvk.Empty() || seen[gvk.String()] {
			return
		}
		seen[gvk.String()] = true
		u := &unstructured.Unstructured{}
		u.SetGroupVersionKind(gvk)
		status = append(status, u)
	}
	for _, g := range statusKinds {
		addStatus(g)
	}
	for k := range cl.typed {
		addStatus(k)
	}

	ids := map[string]bool{}
	var init []client.Object
	for _, o := range objs {
		o = o.DeepCopy()
		gvk := o.GroupVersionKind()
		if gvk.Kind == "" || gvk.Version == "" {
			return nil, fmt.Errorf("a document has no apiVersion or kind:\n%s", short(o.Object))
		}
		if o.GetName() == "" {
			return nil, fmt.Errorf("%s needs metadata.name", gvk.Kind)
		}
		mapping, err := cl.RESTMapping(gvk.GroupKind(), gvk.Version)
		if err != nil {
			return nil, err
		}
		if mapping.Scope.Name() == "namespace" && o.GetNamespace() == "" {
			o.SetNamespace("default")
		}
		key := gvk.GroupKind().String() + "/" + o.GetNamespace() + "/" + o.GetName()
		if ids[key] {
			return nil, fmt.Errorf("%s %s/%s appears twice in the input", gvk.Kind, o.GetNamespace(), o.GetName())
		}
		ids[key] = true
		if o.GetUID() == "" {
			o.SetUID(stableUID(key))
		}
		if ts := o.GetCreationTimestamp(); ts.IsZero() {
			o.SetCreationTimestamp(fixedTime)
		}
		o.SetResourceVersion("")
		init = append(init, o)
	}
	b = b.WithObjects(init...)
	if len(status) > 0 {
		b = b.WithStatusSubresource(status...)
	}
	return b.Build(), nil
}

func describeCluster(objs []*unstructured.Unstructured) []string {
	var out []string
	for _, o := range objs {
		ns := o.GetNamespace()
		if ns != "" {
			ns += "/"
		}
		out = append(out, fmt.Sprintf("%s %s%s", o.GetKind(), ns, o.GetName()))
	}
	sort.Strings(out)
	return out
}

func instanceGVK(rgd *v1alpha1.ResourceGraphDefinition) k8sschema.GroupVersionKind {
	group := rgd.Spec.Schema.Group
	if group == "" {
		group = v1alpha1.KRODomainName
	}
	return k8sschema.GroupVersionKind{Group: group, Version: rgd.Spec.Schema.APIVersion, Kind: rgd.Spec.Schema.Kind}
}

// cleanObject drops server bookkeeping the reader does not need.
func cleanObject(o map[string]any) map[string]any {
	o = runtime.DeepCopyJSON(o)
	// The API server drops empty status and timestamps; the fake client
	// keeps them as null.
	if v, ok := o["status"]; ok && v == nil {
		delete(o, "status")
	}
	if md, ok := o["metadata"].(map[string]any); ok {
		if v, ok := md["creationTimestamp"]; ok && v == nil {
			delete(md, "creationTimestamp")
		}
		delete(md, "managedFields")
		delete(md, "resourceVersion")
		if len(md) == 0 {
			delete(o, "metadata")
		}
	}
	return o
}

// fixedTime is the creationTimestamp of seeded objects, so renders are stable.
var fixedTime = metav1.NewTime(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))

func stableUID(key string) types.UID {
	h := sha256.Sum256([]byte(key))
	return types.UID(fmt.Sprintf("%x-%x-%x-%x-%x", h[0:4], h[4:6], h[6:8], h[8:10], h[10:16]))
}

func short(o map[string]any) string {
	s := fmt.Sprint(o)
	if len(s) > 120 {
		s = s[:120] + "…"
	}
	return s
}

// decodeDocuments reads a YAML (or JSON) stream of objects.
func decodeDocuments(input string) ([]*unstructured.Unstructured, error) {
	dec := k8syaml.NewYAMLOrJSONDecoder(bytes.NewReader([]byte(input)), 4096)
	var out []*unstructured.Unstructured
	for i := 1; ; i++ {
		var raw map[string]any
		if err := dec.Decode(&raw); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			msg := err.Error()
			if strings.Contains(input, "\t") {
				msg += " (YAML does not allow tabs for indentation)"
			}
			return nil, fmt.Errorf("document %d: %s", i, msg)
		}
		if raw == nil {
			continue
		}
		raw = normalize(raw).(map[string]any)
		u := &unstructured.Unstructured{Object: raw}
		if u.GetKind() == "" || u.GetAPIVersion() == "" {
			return nil, fmt.Errorf("document %d has no apiVersion or kind", i)
		}
		if strings.HasSuffix(u.GetKind(), "List") && u.Object["items"] != nil {
			list, err := u.ToList()
			if err != nil {
				return nil, fmt.Errorf("document %d: %w", i, err)
			}
			for j := range list.Items {
				out = append(out, &list.Items[j])
			}
			continue
		}
		out = append(out, u)
	}
	return out, nil
}

// normalize turns float64 integers into int64, as Kubernetes' unstructured
// decoding does, so deep copies and CEL see the same types as on a cluster.
func normalize(v any) any {
	switch x := v.(type) {
	case map[string]any:
		for k, e := range x {
			x[k] = normalize(e)
		}
		return x
	case []any:
		for i, e := range x {
			x[i] = normalize(e)
		}
		return x
	case float64:
		if x == float64(int64(x)) && x < 1<<53 && x > -(1<<53) {
			return int64(x)
		}
		return x
	}
	return v
}

// fromUnstructuredStrict converts u into a typed object, failing on fields
// the type does not have, as the API server does for kro's own CRDs.
func fromUnstructuredStrict(u *unstructured.Unstructured, into any) error {
	if err := runtime.DefaultUnstructuredConverter.FromUnstructuredWithValidation(u.Object, into, true); err != nil {
		return err
	}
	return nil
}

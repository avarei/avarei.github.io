package sim

import (
	"encoding/json"
	"os"
	"testing"
)

func render(t *testing.T, file string, opts Options) Result {
	t.Helper()
	b, err := os.ReadFile("testdata/" + file)
	if err != nil {
		t.Fatal(err)
	}
	r := Render(string(b), opts)
	if os.Getenv("SIM_DUMP") != "" {
		out, _ := json.MarshalIndent(r, "", "  ")
		t.Logf("%s", out)
	}
	t.Logf("== %s %s: %s %v", r.Target, r.State, r.Message, r.Warnings)
	for _, n := range r.Nodes {
		t.Logf("   %-16s %-8s %-9s %s", n.ID, n.Kind, n.State, n.Message)
	}
	return r
}

func states(r Result) map[string]string {
	m := map[string]string{}
	for _, n := range r.Nodes {
		m[n.ID] = n.State
	}
	return m
}

func TestWebApp(t *testing.T) {
	r := render(t, "webapp.yaml", Options{})
	if !r.OK {
		t.Fatalf("%s: %s", r.Stage, r.Error)
	}
	t.Logf("state %s: %s; nodes %v; warnings %v", r.State, r.Message, states(r), r.Warnings)
}

func TestFanIn(t *testing.T) {
	r := render(t, "fanin.yaml", Options{})
	if !r.OK {
		t.Fatalf("%s: %s", r.Stage, r.Error)
	}
	t.Logf("state %s: %s; nodes %v; warnings %v", r.State, r.Message, states(r), r.Warnings)
}

func TestSingleton(t *testing.T) {
	r := render(t, "singleton.yaml", Options{})
	if !r.OK {
		t.Fatalf("%s: %s", r.Stage, r.Error)
	}
	t.Logf("state %s: %s; nodes %v; warnings %v", r.State, r.Message, states(r), r.Warnings)
}

func TestWebAppReady(t *testing.T) {
	r := render(t, "webapp-ready.yaml", Options{})
	if r.State != "Ready" {
		t.Fatalf("state %s: %s", r.State, r.Message)
	}
	st := r.Instance["status"].(map[string]any)
	if st["url"] != "k8s-default-testapp-123.elb.amazonaws.com" || st["state"] != "ACTIVE" {
		t.Fatalf("instance status %v", st)
	}
	for _, n := range r.Nodes {
		if n.ID == "deployment" {
			spec := n.Objects[0]["spec"].(map[string]any)
			if spec["replicas"] != int64(1) {
				t.Fatalf("replicas %#v", spec["replicas"])
			}
			if _, ok := n.Objects[0]["status"]; !ok {
				t.Fatalf("observed status lost")
			}
		}
	}
}

func TestWebAppNoGate(t *testing.T) {
	r := render(t, "webapp.yaml", Options{NoGate: true})
	s := states(r)
	if s["service"] != "applied" || s["ingress"] != "applied" || s["deployment"] != "waiting" {
		t.Fatalf("states %v", s)
	}
}

func TestErrors(t *testing.T) {
	cases := map[string]string{
		"input":    "apiVersion: v1\nkind: ConfigMap\nmetadata: {name: x}\n",
		"rgd":      "apiVersion: kro.run/v1alpha1\nkind: ResourceGraphDefinition\nmetadata: {name: x}\nspec:\n  schema: {apiVersion: v1alpha1, kind: X, spec: {a: string}}\n  resources:\n  - id: cm\n    template:\n      apiVersion: v1\n      kind: ConfigMap\n      metadata: {name: '${schema.spec.nope}'}\n",
		"instance": "apiVersion: kro.run/v1alpha1\nkind: ResourceGraphDefinition\nmetadata: {name: x}\nspec:\n  schema: {apiVersion: v1alpha1, kind: X, spec: {a: string | required=true}}\n  resources:\n  - id: cm\n    template:\n      apiVersion: v1\n      kind: ConfigMap\n      metadata: {name: '${schema.spec.a}'}\n---\napiVersion: kro.run/v1alpha1\nkind: X\nmetadata: {name: one}\nspec: {}\n",
	}
	for stage, in := range cases {
		r := Render(in, Options{})
		if r.OK || r.Stage != stage {
			t.Errorf("%s: got ok=%v stage=%q error=%q", stage, r.OK, r.Stage, r.Error)
		} else {
			t.Logf("%s: %s", stage, r.Error)
		}
	}
}

func TestExamples(t *testing.T) {
	for _, f := range []string{"ex-webapp.yaml", "ex-foreach.yaml", "ex-externalref.yaml", "ex-fanin.yaml"} {
		r := render(t, f, Options{})
		if !r.OK || r.State != "Ready" {
			t.Errorf("%s: ok=%v stage=%s %s; state %s: %s", f, r.OK, r.Stage, r.Error, r.State, r.Message)
		}
		if r.Instance != nil {
			t.Logf("   instance status %v", r.Instance["status"])
		}
	}
}

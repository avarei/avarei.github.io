package sim

// An offline stand-in for the API server's discovery and OpenAPI endpoints.
//
// kro asks the cluster two things about every kind it renders: its REST
// mapping (plural resource name and scope) and its OpenAPI schema (to type
// check CEL against fields). Without a cluster, the mapping comes from a table
// of built-in kinds plus any CRDs in the input, and falls back to guessing a
// namespaced resource. The schema comes from CRDs in the input; any other kind
// gets a schema that accepts anything, so its fields are dyn to CEL.

import (
	"fmt"
	"sort"
	"strings"
	"sync"

	extv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	k8sschema "k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/kube-openapi/pkg/validation/spec"

	kroschema "github.com/kubernetes-sigs/kro/pkg/graph/schema"
)

// clusterScoped lists the built-in kinds that are not namespaced. Every other
// kind is namespaced unless a CRD in the input says otherwise.
var clusterScoped = map[k8sschema.GroupKind]bool{
	{Group: "", Kind: "Namespace"}:                                                       true,
	{Group: "", Kind: "Node"}:                                                            true,
	{Group: "", Kind: "PersistentVolume"}:                                                true,
	{Group: "", Kind: "ComponentStatus"}:                                                 true,
	{Group: "rbac.authorization.k8s.io", Kind: "ClusterRole"}:                            true,
	{Group: "rbac.authorization.k8s.io", Kind: "ClusterRoleBinding"}:                     true,
	{Group: "storage.k8s.io", Kind: "StorageClass"}:                                      true,
	{Group: "storage.k8s.io", Kind: "CSIDriver"}:                                         true,
	{Group: "storage.k8s.io", Kind: "CSINode"}:                                           true,
	{Group: "storage.k8s.io", Kind: "VolumeAttachment"}:                                  true,
	{Group: "apiextensions.k8s.io", Kind: "CustomResourceDefinition"}:                    true,
	{Group: "apiregistration.k8s.io", Kind: "APIService"}:                                true,
	{Group: "scheduling.k8s.io", Kind: "PriorityClass"}:                                  true,
	{Group: "networking.k8s.io", Kind: "IngressClass"}:                                   true,
	{Group: "node.k8s.io", Kind: "RuntimeClass"}:                                         true,
	{Group: "admissionregistration.k8s.io", Kind: "ValidatingWebhookConfiguration"}:      true,
	{Group: "admissionregistration.k8s.io", Kind: "MutatingWebhookConfiguration"}:        true,
	{Group: "admissionregistration.k8s.io", Kind: "ValidatingAdmissionPolicy"}:           true,
	{Group: "admissionregistration.k8s.io", Kind: "ValidatingAdmissionPolicyBinding"}:    true,
	{Group: "admissionregistration.k8s.io", Kind: "MutatingAdmissionPolicy"}:             true,
	{Group: "admissionregistration.k8s.io", Kind: "MutatingAdmissionPolicyBinding"}:      true,
	{Group: "certificates.k8s.io", Kind: "CertificateSigningRequest"}:                    true,
	{Group: "flowcontrol.apiserver.k8s.io", Kind: "FlowSchema"}:                          true,
	{Group: "flowcontrol.apiserver.k8s.io", Kind: "PriorityLevelConfiguration"}:          true,
	{Group: "kro.run", Kind: "ResourceGraphDefinition"}:                                  true,
	{Group: "internal.kro.run", Kind: "GraphRevision"}:                                   true,
	{Group: "resource.k8s.io", Kind: "DeviceClass"}:                                      true,
	{Group: "resource.k8s.io", Kind: "ResourceSlice"}:                                    true,
	{Group: "gateway.networking.k8s.io", Kind: "GatewayClass"}:                           true,
	{Group: "cert-manager.io", Kind: "ClusterIssuer"}:                                    true,
}

// irregular plurals of built-in kinds that the "kind + s" guess gets wrong.
var irregularPlural = map[string]string{
	"Endpoints":             "endpoints",
	"PodSecurityPolicy":     "podsecuritypolicies",
	"NetworkPolicy":         "networkpolicies",
	"Ingress":               "ingresses",
	"IngressClass":          "ingressclasses",
	"StorageClass":          "storageclasses",
	"PriorityClass":         "priorityclasses",
	"RuntimeClass":          "runtimeclasses",
	"DeviceClass":           "deviceclasses",
	"GatewayClass":          "gatewayclasses",
	"PodDisruptionBudget":   "poddisruptionbudgets",
	"ComponentStatus":       "componentstatuses",
	"EndpointSlice":         "endpointslices",
	"ResourceClaimTemplate": "resourceclaimtemplates",
}

// cluster answers the discovery and schema questions kro asks.
type cluster struct {
	mu      sync.Mutex
	mapper  *meta.DefaultRESTMapper
	scopes  map[k8sschema.GroupKind]meta.RESTScope
	plurals map[k8sschema.GroupKind]string
	schemas map[k8sschema.GroupVersionKind]*spec.Schema
	// guessed records kinds whose mapping is an assumption, for warnings.
	guessed map[k8sschema.GroupKind]bool
	// typed records kinds that are type checked against a real schema.
	typed map[k8sschema.GroupVersionKind]bool
}

func newCluster() *cluster {
	return &cluster{
		mapper:  meta.NewDefaultRESTMapper(nil),
		scopes:  map[k8sschema.GroupKind]meta.RESTScope{},
		plurals: map[k8sschema.GroupKind]string{},
		schemas: map[k8sschema.GroupVersionKind]*spec.Schema{},
		guessed: map[k8sschema.GroupKind]bool{},
		typed:   map[k8sschema.GroupVersionKind]bool{},
	}
}

// addKind registers a kind with an explicit plural and scope.
func (c *cluster) addKind(gvk k8sschema.GroupVersionKind, plural string, namespaced bool) {
	scope := meta.RESTScopeRoot
	if namespaced {
		scope = meta.RESTScopeNamespace
	}
	gk := gvk.GroupKind()
	c.scopes[gk] = scope
	c.plurals[gk] = plural
	c.mapper.AddSpecific(gvk,
		gvk.GroupVersion().WithResource(plural),
		gvk.GroupVersion().WithResource(strings.ToLower(gvk.Kind)),
		scope)
}

// addCRD registers a CRD's kind, scope and per-version schemas.
func (c *cluster) addCRD(crd *extv1.CustomResourceDefinition) error {
	for _, v := range crd.Spec.Versions {
		gvk := k8sschema.GroupVersionKind{Group: crd.Spec.Group, Version: v.Name, Kind: crd.Spec.Names.Kind}
		plural := crd.Spec.Names.Plural
		if plural == "" {
			plural = guessPlural(gvk.Kind)
		}
		c.addKind(gvk, plural, crd.Spec.Scope != extv1.ClusterScoped)
		if v.Schema == nil || v.Schema.OpenAPIV3Schema == nil {
			continue
		}
		s, err := kroschema.ConvertJSONSchemaPropsToSpecSchema(v.Schema.OpenAPIV3Schema)
		if err != nil {
			return fmt.Errorf("CRD %s, version %s: %w", crd.Name, v.Name, err)
		}
		c.schemas[gvk] = withObjectFields(s)
		c.typed[gvk] = true
	}
	return nil
}

// withObjectFields adds what the API server publishes on every kind but a
// CRD's openAPIV3Schema leaves out: apiVersion, kind and metadata.
func withObjectFields(s *spec.Schema) *spec.Schema {
	out := *s
	props := make(map[string]spec.Schema, len(s.Properties)+3)
	for k, v := range s.Properties {
		props[k] = v
	}
	for _, k := range []string{"apiVersion", "kind"} {
		if _, ok := props[k]; !ok {
			props[k] = spec.Schema{SchemaProps: spec.SchemaProps{Type: []string{"string"}}}
		}
	}
	if _, ok := props["metadata"]; !ok {
		props["metadata"] = *anySchema()
	}
	out.Properties = props
	return &out
}

// anySchema accepts any object: CEL sees its fields as dyn.
func anySchema() *spec.Schema {
	return &spec.Schema{
		SchemaProps: spec.SchemaProps{Type: []string{"object"}},
		VendorExtensible: spec.VendorExtensible{Extensions: spec.Extensions{
			"x-kubernetes-preserve-unknown-fields": true,
		}},
	}
}

func guessPlural(kind string) string {
	if p, ok := irregularPlural[kind]; ok {
		return p
	}
	plural, _ := meta.UnsafeGuessKindToResource(k8sschema.GroupVersionKind{Kind: kind})
	return plural.Resource
}

// ensure registers a kind the input never declared, from the built-in table
// or by guessing a namespaced resource.
func (c *cluster) ensure(gvk k8sschema.GroupVersionKind) {
	gk := gvk.GroupKind()
	if _, err := c.mapper.RESTMapping(gk, gvk.Version); err == nil {
		return
	}
	plural, ok := c.plurals[gk]
	if !ok {
		plural = guessPlural(gvk.Kind)
	}
	namespaced := !clusterScoped[gk]
	if s, ok := c.scopes[gk]; ok {
		namespaced = s.Name() == meta.RESTScopeNameNamespace
	} else if gvk.Group != "" && !strings.HasSuffix(gvk.Group, ".k8s.io") && !builtinGroups[gvk.Group] {
		c.guessed[gk] = true
	}
	c.addKind(gvk, plural, namespaced)
}

// builtinGroups are API groups served by Kubernetes itself.
var builtinGroups = map[string]bool{"apps": true, "batch": true, "policy": true, "autoscaling": true}

// ResolveSchema implements resolver.SchemaResolver.
func (c *cluster) ResolveSchema(gvk k8sschema.GroupVersionKind) (*spec.Schema, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if s, ok := c.schemas[gvk]; ok {
		return s, nil
	}
	return anySchema(), nil
}

// guessedKinds lists kinds whose scope was assumed, for a warning.
func (c *cluster) guessedKinds() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []string
	for gk := range c.guessed {
		out = append(out, gk.String())
	}
	sort.Strings(out)
	return out
}

// The meta.RESTMapper methods register unknown kinds on first use, so the
// compiler, the executor and the fake client all agree on every mapping.

func (c *cluster) KindFor(resource k8sschema.GroupVersionResource) (k8sschema.GroupVersionKind, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.mapper.KindFor(resource)
}

func (c *cluster) KindsFor(resource k8sschema.GroupVersionResource) ([]k8sschema.GroupVersionKind, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.mapper.KindsFor(resource)
}

func (c *cluster) ResourceFor(input k8sschema.GroupVersionResource) (k8sschema.GroupVersionResource, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.mapper.ResourceFor(input)
}

func (c *cluster) ResourcesFor(input k8sschema.GroupVersionResource) ([]k8sschema.GroupVersionResource, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.mapper.ResourcesFor(input)
}

func (c *cluster) RESTMapping(gk k8sschema.GroupKind, versions ...string) (*meta.RESTMapping, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, v := range versions {
		if v != "" {
			c.ensure(gk.WithVersion(v))
		}
	}
	return c.mapper.RESTMapping(gk, versions...)
}

func (c *cluster) RESTMappings(gk k8sschema.GroupKind, versions ...string) ([]*meta.RESTMapping, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, v := range versions {
		if v != "" {
			c.ensure(gk.WithVersion(v))
		}
	}
	return c.mapper.RESTMappings(gk, versions...)
}

func (c *cluster) ResourceSingularizer(resource string) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.mapper.ResourceSingularizer(resource)
}

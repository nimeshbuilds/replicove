package capture

import (
	"context"
	"strings"
	"testing"

	api "github.com/nimeshbuilds/cluster-replica/api/v1alpha1"
	"github.com/nimeshbuilds/cluster-replica/internal/planner"
	"github.com/nimeshbuilds/cluster-replica/internal/policy"
	"github.com/nimeshbuilds/cluster-replica/internal/state"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/version"
	discoveryfake "k8s.io/client-go/discovery/fake"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	ktesting "k8s.io/client-go/testing"
)

func chartWorkload(name string, containers []any) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps/v1",
		"kind":       "Deployment",
		"metadata":   map[string]any{"name": name, "namespace": "source"},
		"spec": map[string]any{
			"template": map[string]any{
				"spec": map[string]any{"containers": containers},
			},
		},
	}}
}

func optionalEnvContainer(secret string) map[string]any {
	return map[string]any{
		"name": "app",
		"env": []any{map[string]any{
			"name": "TOKEN",
			"valueFrom": map[string]any{
				"secretKeyRef": map[string]any{"name": secret, "key": "token", "optional": true},
			},
		}},
	}
}

func requiredEnvContainer(secret string) map[string]any {
	return map[string]any{
		"name": "app",
		"env": []any{map[string]any{
			"name": "TOKEN",
			"valueFrom": map[string]any{
				"secretKeyRef": map[string]any{"name": secret, "key": "token"},
			},
		}},
	}
}

func optionalEnvFromContainer(secret string) map[string]any {
	return map[string]any{
		"name": "app",
		"envFrom": []any{map[string]any{
			"secretRef": map[string]any{"name": secret, "optional": true},
		}},
	}
}

func optionalRefCapture(t *testing.T, grantSecrets []api.NamespacedName, chartObjects []*unstructured.Unstructured) (*state.Plan, error) {
	t.Helper()
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	_ = appsv1.AddToScheme(scheme)
	objects := []runtime.Object{
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "allowed", Namespace: "source", UID: "secret"}, Data: map[string][]byte{"value": []byte("fixture-only")}},
	}
	dyn := dynamicfake.NewSimpleDynamicClient(scheme, objects...)
	disc := discoveryStub{
		FakeDiscovery: &discoveryfake.FakeDiscovery{Fake: &ktesting.Fake{}, FakedServerVersion: &version.Info{GitVersion: "v1.36.4"}},
		lists: []*metav1.APIResourceList{
			{GroupVersion: "v1", APIResources: []metav1.APIResource{
				{Name: "configmaps", Kind: "ConfigMap", Namespaced: true, Verbs: []string{"list", "get"}},
				{Name: "secrets", Kind: "Secret", Namespaced: true, Verbs: []string{"list", "get"}},
			}},
			{GroupVersion: "apps/v1", APIResources: []metav1.APIResource{
				{Name: "deployments", Kind: "Deployment", Namespaced: true, Verbs: []string{"list", "get"}},
			}},
		},
	}
	pkg := &state.Package{ID: "source/tools", SourceNamespace: "source", SourceName: "tools", Namespace: "source", Name: "tools", ChartName: "tools", ChartVersion: "0.1.0"}
	reader := &Reader{Dynamic: dyn, Discovery: disc, testCharts: func(context.Context, api.NamespacedName, *api.ReplicationSpec, string) (*state.Package, []*unstructured.Unstructured, error) {
		return pkg, chartObjects, nil
	}}
	grant := &api.ReplicaGrant{Spec: api.ReplicaGrantSpec{
		Resources:    []api.ResourceRule{{Kind: "ConfigMap"}, {Kind: "Secret"}, {Group: "apps", Kind: "Deployment"}},
		Secrets:      grantSecrets,
		HelmReleases: []api.NamespacedName{{Namespace: "source", Name: "tools"}},
	}}
	request := &api.ClusterReplica{Spec: api.ClusterReplicaSpec{Replication: &api.ReplicationSpec{
		Secrets:      "Snapshot",
		HelmReleases: []api.NamespacedName{{Namespace: "source", Name: "tools"}},
	}}}
	return reader.Capture(context.Background(), request, grant, policy.Resolution{Namespaces: []string{"source"}, MaxObjects: 10})
}

func planHas(plan *state.Plan, kind, name string) bool {
	for _, obj := range plan.Objects {
		if obj.Kind == kind && obj.SourceName == name && obj.SourceNamespace == "source" {
			return true
		}
	}
	return false
}

func notesMention(plan *state.Plan, name string) bool {
	for _, n := range plan.Notes {
		if strings.Contains(n, name) {
			return true
		}
	}
	return false
}

func notesLeakData(plan *state.Plan, values ...string) string {
	joined := strings.Join(plan.Notes, "\n")
	for _, v := range values {
		if v != "" && strings.Contains(joined, v) {
			return v
		}
	}
	return ""
}

func TestOptionalUngrantedSecretRefIsOmittedWithWarning(t *testing.T) {
	secretData := "fixture-secret-value"
	plan, err := optionalRefCapture(t, []api.NamespacedName{{Namespace: "source", Name: "allowed"}}, []*unstructured.Unstructured{
		chartWorkload("app", []any{optionalEnvContainer("unlisted")}),
		chartFixtureObject("Secret", "unlisted", "Opaque", map[string]any{"token": secretData}),
	})
	if err != nil {
		t.Fatal(err)
	}
	if !planHas(plan, "Deployment", "app") {
		t.Fatal("workload was not captured")
	}
	if planHas(plan, "Secret", "unlisted") {
		t.Fatal("ungranted optional Secret was captured")
	}
	if !notesMention(plan, "unlisted") {
		t.Fatalf("missing omission warning: %v", plan.Notes)
	}
	if leak := notesLeakData(plan, secretData, "token"); leak != "" {
		t.Fatalf("omission note leaked secret data %q: %v", leak, plan.Notes)
	}
}

func TestOptionalGrantedSecretRefIsCaptured(t *testing.T) {
	plan, err := optionalRefCapture(t, []api.NamespacedName{{Namespace: "source", Name: "allowed"}}, []*unstructured.Unstructured{
		chartWorkload("app", []any{optionalEnvFromContainer("allowed")}),
		chartFixtureObject("Secret", "allowed", "Opaque", map[string]any{"token": "Zml4dHVyZS1vbmx5"}),
	})
	if err != nil {
		t.Fatal(err)
	}
	if !planHas(plan, "Deployment", "app") || !planHas(plan, "Secret", "allowed") {
		t.Fatal("optional granted Secret was not captured")
	}
	if notesMention(plan, "allowed") {
		t.Fatalf("granted optional Secret recorded an omission: %v", plan.Notes)
	}
}

func TestNonOptionalUngrantedSecretRefFails(t *testing.T) {
	_, err := optionalRefCapture(t, []api.NamespacedName{{Namespace: "source", Name: "allowed"}}, []*unstructured.Unstructured{
		chartWorkload("app", []any{requiredEnvContainer("unlisted")}),
		chartFixtureObject("Secret", "unlisted", "Opaque", map[string]any{"token": "Zml4dHVyZS1vbmx5"}),
	})
	if err == nil {
		t.Fatal("non-optional ungranted Secret was accepted")
	}
	var p *planner.Problem
	if !errorsAsProblem(err, &p) || p.Reason != "MissingDependency" {
		t.Fatalf("got %v", err)
	}
}

func TestOptionalRefToBlockedSecretTypeIsOmitted(t *testing.T) {
	plan, err := optionalRefCapture(t, []api.NamespacedName{{Namespace: "source", Name: "allowed"}}, []*unstructured.Unstructured{
		chartWorkload("app", []any{optionalEnvContainer("tools-sa-token")}),
		chartFixtureObject("Secret", "tools-sa-token", "kubernetes.io/service-account-token", map[string]any{"token": "Zml4dHVyZS1vbmx5"}),
	})
	if err != nil {
		t.Fatal(err)
	}
	if !planHas(plan, "Deployment", "app") {
		t.Fatal("workload was not captured")
	}
	if planHas(plan, "Secret", "tools-sa-token") {
		t.Fatal("blocked Secret type was captured through an optional ref")
	}
	if !notesMention(plan, "tools-sa-token") {
		t.Fatalf("missing omission warning for blocked type: %v", plan.Notes)
	}
}

func errorsAsProblem(err error, dest **planner.Problem) bool {
	p, ok := err.(*planner.Problem)
	if !ok {
		return false
	}
	*dest = p
	return true
}

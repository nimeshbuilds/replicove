package capture

import (
	"context"
	"testing"

	api "github.com/nimeshbuilds/cluster-replica/api/v1alpha1"
	"github.com/nimeshbuilds/cluster-replica/internal/policy"
	"github.com/nimeshbuilds/cluster-replica/internal/state"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/version"
	discoveryfake "k8s.io/client-go/discovery/fake"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	ktesting "k8s.io/client-go/testing"
)

func chartFixtureObject(kind, name, typ string, data map[string]any) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       kind,
		"metadata":   map[string]any{"name": name, "namespace": "source"},
	}}
	if typ != "" {
		obj.Object["type"] = typ
	}
	if data != nil {
		obj.Object["data"] = data
	}
	return obj
}

func TestChartObjectsUseSecretAllowList(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	objects := []runtime.Object{
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "settings", Namespace: "source", UID: "cm"}, Data: map[string]string{"mode": "test"}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "allowed", Namespace: "source", UID: "secret"}, Data: map[string][]byte{"value": []byte("fixture-only")}},
	}
	dyn := dynamicfake.NewSimpleDynamicClient(scheme, objects...)
	disc := discoveryStub{FakeDiscovery: &discoveryfake.FakeDiscovery{Fake: &ktesting.Fake{}, FakedServerVersion: &version.Info{GitVersion: "v1.36.4"}}, lists: []*metav1.APIResourceList{{GroupVersion: "v1", APIResources: []metav1.APIResource{{Name: "configmaps", Kind: "ConfigMap", Namespaced: true, Verbs: []string{"list", "get"}}, {Name: "secrets", Kind: "Secret", Namespaced: true, Verbs: []string{"list", "get"}}}}}}
	pkg := &state.Package{ID: "source/tools", SourceNamespace: "source", SourceName: "tools", Namespace: "source", Name: "tools", ChartName: "tools", ChartVersion: "0.1.0"}
	chartObjects := []*unstructured.Unstructured{
		chartFixtureObject("ConfigMap", "chart-settings", "", map[string]any{"mode": "chart"}),
		chartFixtureObject("Secret", "allowed", "Opaque", map[string]any{"value": "Zml4dHVyZS1vbmx5"}),
		chartFixtureObject("Secret", "unlisted", "Opaque", map[string]any{"value": "Zml4dHVyZS1vbmx5"}),
	}
	reader := &Reader{Dynamic: dyn, Discovery: disc, testCharts: func(context.Context, api.NamespacedName, *api.ReplicationSpec, string) (*state.Package, []*unstructured.Unstructured, error) {
		return pkg, chartObjects, nil
	}}
	grant := &api.ReplicaGrant{Spec: api.ReplicaGrantSpec{Resources: []api.ResourceRule{{Kind: "ConfigMap"}, {Kind: "Secret"}}, Secrets: []api.NamespacedName{{Namespace: "source", Name: "allowed"}}, HelmReleases: []api.NamespacedName{{Namespace: "source", Name: "tools"}}}}
	request := &api.ClusterReplica{Spec: api.ClusterReplicaSpec{Replication: &api.ReplicationSpec{Secrets: "Snapshot", HelmReleases: []api.NamespacedName{{Namespace: "source", Name: "tools"}}}}}
	plan, err := reader.Capture(context.Background(), request, grant, policy.Resolution{Namespaces: []string{"source"}, MaxObjects: 10})
	if err != nil {
		t.Fatal(err)
	}
	has := func(kind, name string) bool {
		for _, obj := range plan.Objects {
			if obj.Kind == kind && obj.SourceName == name && obj.SourceNamespace == "source" {
				return true
			}
		}
		return false
	}
	if !has("Secret", "allowed") {
		t.Fatal("granted chart Secret was not captured")
	}
	if has("Secret", "unlisted") {
		t.Fatal("ungranted chart Secret was captured")
	}
	if !has("ConfigMap", "chart-settings") || !has("ConfigMap", "settings") {
		t.Fatal("non-Secret objects were affected")
	}
	if plan.Omitted["not-selected"] < 1 {
		t.Fatalf("ungranted chart Secret was not counted in plan.Omitted: %v", plan.Omitted)
	}

	request.Spec.Replication.Secrets = "None"
	dyn.ClearActions()
	plan, err = reader.Capture(context.Background(), request, grant, policy.Resolution{Namespaces: []string{"source"}, MaxObjects: 10})
	if err != nil {
		t.Fatal(err)
	}
	for _, obj := range plan.Objects {
		if obj.Kind == "Secret" {
			t.Fatalf("Secret %s captured despite Secrets=None", obj.SourceName)
		}
	}
	if !has("ConfigMap", "chart-settings") || !has("ConfigMap", "settings") {
		t.Fatal("non-Secret objects dropped when Secrets=None")
	}
	for _, action := range dyn.Actions() {
		if action.GetResource().Resource == "secrets" {
			t.Fatal("read Secrets despite Secrets=None")
		}
	}
}

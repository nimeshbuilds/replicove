package helm

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/nimeshbuilds/cluster-replica/internal/catalog"
	runtimeprovider "github.com/nimeshbuilds/cluster-replica/internal/runtime"
	"helm.sh/helm/v4/pkg/chart"
	"helm.sh/helm/v4/pkg/release"
	releasev1 "helm.sh/helm/v4/pkg/release/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestNamespaceSlotPreservesExistingVCluster(t *testing.T) {
	req := runtimeprovider.Request{Namespace: "lab", OwnerUID: "uid", Reference: catalog.Resolve("uid")}
	for _, tc := range []struct {
		name, namespace, release string
		blocked                  bool
	}{
		{"own", "lab", req.Reference.ReleaseName, false},
		{"foreign", "lab", "independent", true},
		{"other namespace", "another-lab", "independent", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			_ = corev1.AddToScheme(scheme)
			service := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "virtual-api", Namespace: tc.namespace, Labels: map[string]string{"app": "vcluster", "release": tc.release}}}
			p := &Provider{Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(service).Build()}
			err := p.namespaceAvailable(context.Background(), req)
			if tc.blocked != errors.Is(err, runtimeprovider.ErrNamespaceInUse) {
				t.Fatalf("namespace slot: %v", err)
			}
			if err != nil && !tc.blocked {
				t.Fatal(err)
			}
		})
	}
}

func TestReleaseOwnershipRequiresUIDNamespaceAndName(t *testing.T) {
	req := runtimeprovider.Request{Namespace: "lab", OwnerUID: "uid", Reference: catalog.Resolve("uid")}
	for _, tc := range []struct {
		name, namespace, uid string
		want                 bool
	}{
		{req.Reference.ReleaseName, "lab", "uid", true},
		{req.Reference.ReleaseName, "lab", "other", false},
		{req.Reference.ReleaseName, "lab", "", false},
		{req.Reference.ReleaseName, "other", "uid", false},
		{"other", "lab", "uid", false},
	} {
		a, err := release.NewAccessor(&releasev1.Release{Name: tc.name, Namespace: tc.namespace, Labels: map[string]string{catalog.OwnerLabel: tc.uid}})
		if err != nil {
			t.Fatal(err)
		}
		if Owned(a, req) != tc.want {
			t.Fatalf("incorrect ownership decision: %+v", tc)
		}
	}
}

func TestManifestCleanupRejectsClusterAndForeignNamespaceResources(t *testing.T) {
	for _, manifest := range []string{
		"apiVersion: v1\nkind: Namespace\nmetadata:\n  name: protected\n",
		"apiVersion: v1\nkind: Secret\nmetadata:\n  name: protected\n  namespace: production\n",
	} {
		if _, err := manifestObjects(manifest, "lab"); err == nil {
			t.Fatal("accepted cleanup outside namespace contract")
		}
	}
}

func TestCleanupDoesNotTreatRetainedOrForeignObjectsAsGone(t *testing.T) {
	manifest := "apiVersion: v1\nkind: Service\nmetadata:\n  name: example\n  namespace: lab\n"
	objects, err := manifestObjects(manifest, "lab")
	if err != nil {
		t.Fatal(err)
	}
	req := runtimeprovider.Request{Namespace: "lab", OwnerUID: "uid", Reference: catalog.Resolve("uid")}
	for _, tc := range []struct {
		name       string
		annotation map[string]string
		want       error
	}{
		{"foreign", map[string]string{}, runtimeprovider.ErrOwnership},
		{"retained", map[string]string{"meta.helm.sh/release-name": req.Reference.ReleaseName, "meta.helm.sh/release-namespace": "lab", "helm.sh/resource-policy": "keep"}, runtimeprovider.ErrCleanupIncomplete},
	} {
		t.Run(tc.name, func(t *testing.T) {
			obj := objects[0].DeepCopy()
			obj.SetAnnotations(tc.annotation)
			obj.SetLabels(map[string]string{"app.kubernetes.io/managed-by": "Helm"})
			p := &Provider{Client: fake.NewClientBuilder().WithObjects(obj).Build()}
			_, err := p.remaining(context.Background(), objects, req)
			if !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
		})
	}
}

func TestObserveRequiresCurrentReadyOwnedDeployment(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := appsv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	req := runtimeprovider.Request{Namespace: "lab", OwnerUID: "uid", Reference: catalog.Resolve("uid")}
	replicas := int32(1)
	set := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "control-plane", Namespace: "lab", Generation: 2, Labels: map[string]string{catalog.OwnerLabel: "uid"}, Annotations: map[string]string{"meta.helm.sh/release-name": req.Reference.ReleaseName, "meta.helm.sh/release-namespace": "lab"}}, Spec: appsv1.DeploymentSpec{Replicas: &replicas}, Status: appsv1.DeploymentStatus{ObservedGeneration: 1, ReadyReplicas: 1, AvailableReplicas: 1, UpdatedReplicas: 1}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(set).WithObjects(set).Build()
	p := &Provider{Client: c}
	got, err := p.observe(context.Background(), req)
	if err != nil || got.Ready {
		t.Fatal("stale Deployment status reported ready")
	}
	set.Status.ObservedGeneration = 2
	if err := c.Status().Update(context.Background(), set); err != nil {
		t.Fatal(err)
	}
	got, err = p.observe(context.Background(), req)
	if err != nil || !got.Ready {
		t.Fatalf("owned current ready set not recognized: %v", err)
	}
}

func pinned(t *testing.T, profile string) catalog.Entry {
	t.Helper()
	e, ok := catalog.Lookup(profile)
	if !ok {
		t.Fatalf("profile %s is not in the catalog", profile)
	}
	return e
}

func TestArchiveDigestIsCheckedBeforeParsing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "chart.tgz")
	if err := os.WriteFile(path, []byte("untrusted chart content"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, profile := range catalog.Profiles() {
		if _, err := LoadChart(context.Background(), pinned(t, profile), path); err == nil {
			t.Fatalf("%s accepted unpinned archive", profile)
		}
	}
}

// fixtureChart builds a minimal valid chart archive.
func fixtureChart(t *testing.T, version string) (string, string) {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	body := []byte("apiVersion: v2\nname: fixture\nversion: " + version + "\n")
	if err := tw.WriteHeader(&tar.Header{Name: "fixture/Chart.yaml", Mode: 0600, Size: int64(len(body))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(body); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "fixture-"+version+".tgz")
	if err := os.WriteFile(path, buf.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	return path, fmt.Sprintf("%x", sha256.Sum256(buf.Bytes()))
}

func TestChartPathsSelectTheArchiveMatchingTheProfilePin(t *testing.T) {
	first, firstSHA := fixtureChart(t, "1.0.0")
	second, secondSHA := fixtureChart(t, "2.0.0")
	// An unreachable URL proves supplied archives never fall back to a download.
	entry := func(sha string) catalog.Entry {
		return catalog.Entry{Profile: "fixture", ChartVersion: "x", ChartURL: "http://127.0.0.1:1/unreachable.tgz", ChartSHA256: sha}
	}
	for _, tc := range []struct {
		sha, want string
		paths     []string
	}{
		{firstSHA, "1.0.0", []string{first}},
		{firstSHA, "1.0.0", []string{second, first}},
		{secondSHA, "2.0.0", []string{first, second}},
	} {
		ch, err := LoadChart(context.Background(), entry(tc.sha), tc.paths...)
		if err != nil {
			t.Fatal(err)
		}
		accessor, err := chart.NewAccessor(ch)
		if err != nil || accessor.MetadataAsMap()["Version"] != tc.want {
			t.Fatalf("loaded the wrong archive: %v %v", accessor.MetadataAsMap()["Version"], err)
		}
	}
	other := strings.Repeat("0", 64)
	if _, err := LoadChart(context.Background(), entry(other), first, second); err == nil || !strings.Contains(err.Error(), "SHA-256 mismatch") {
		t.Fatalf("no matching archive must fail without download: %v", err)
	}
	if _, err := LoadChart(context.Background(), entry(firstSHA), filepath.Join(t.TempDir(), "absent.tgz"), first); err == nil {
		t.Fatal("unreadable administrator archive was ignored")
	}
	if _, err := LoadChart(context.Background(), catalog.Entry{Profile: "unknown"}, first); err == nil {
		t.Fatal("loaded a chart for a profile without a pin")
	}
}

func TestEnsureRejectsUnknownProfileAndForeignPin(t *testing.T) {
	p := &Provider{Namespace: "lab"}
	unknown := catalog.ResolveProfile("uid", "vcluster-0.37.9-lab")
	crossed := catalog.ResolveProfile("uid", catalog.Profile0378)
	crossed.ChartVersion, crossed.ChartSHA256 = catalog.ChartVersion, catalog.ChartSHA256
	for _, ref := range []runtimeprovider.Request{
		{Namespace: "lab", OwnerUID: "uid", Reference: unknown},
		{Namespace: "lab", OwnerUID: "uid", Reference: crossed},
	} {
		if _, err := p.Ensure(context.Background(), ref); !errors.Is(err, runtimeprovider.ErrProfileMismatch) {
			t.Fatalf("got %v for %+v", err, ref.Reference)
		}
	}
}

func TestObserveUsesTheWorkloadOfEachProfile(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := appsv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	replicas := int32(1)
	for _, profile := range []string{catalog.PersistentProfile, catalog.PersistentProfile0378} {
		req := runtimeprovider.Request{Namespace: "lab", OwnerUID: "uid", Reference: catalog.ResolveProfile("uid", profile)}
		set := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: req.Reference.ReleaseName, Namespace: "lab", Generation: 1, Labels: map[string]string{catalog.OwnerLabel: "uid"}, Annotations: map[string]string{"meta.helm.sh/release-name": req.Reference.ReleaseName, "meta.helm.sh/release-namespace": "lab"}}, Spec: appsv1.StatefulSetSpec{Replicas: &replicas}, Status: appsv1.StatefulSetStatus{ObservedGeneration: 1, ReadyReplicas: 1, UpdatedReplicas: 1}}
		p := &Provider{Client: fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(set).WithObjects(set).Build()}
		got, err := p.observe(context.Background(), req)
		if err != nil || !got.Ready {
			t.Fatalf("%s: ready StatefulSet not observed: %v", profile, err)
		}
	}
}

func TestChartPathFlagStaysCompatible(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want []string
	}{
		{nil, nil},
		{[]string{"--chart-path", "/charts/vcluster-0.37.1.tgz"}, []string{"/charts/vcluster-0.37.1.tgz"}},
		{[]string{"--chart-path=/charts/vcluster-0.37.1.tgz"}, []string{"/charts/vcluster-0.37.1.tgz"}},
		{[]string{"-chart-path=/charts/vcluster-0.37.1.tgz"}, []string{"/charts/vcluster-0.37.1.tgz"}},
		{[]string{"--chart-path="}, nil},
		{[]string{"--chart-path=/a.tgz", "--chart-path", "/b.tgz"}, []string{"/a.tgz", "/b.tgz"}},
	} {
		var paths ChartPaths
		fs := flag.NewFlagSet("operator", flag.ContinueOnError)
		fs.Var(&paths, "chart-path", "")
		if err := fs.Parse(tc.args); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal([]string(paths), tc.want) {
			t.Fatalf("%v parsed as %v", tc.args, paths)
		}
	}
}

// The shipped install manifests pass operator arguments that must still parse
// with the same meaning; none of them sets --chart-path today.
func TestShippedOperatorArgumentsStillParse(t *testing.T) {
	files, err := filepath.Glob(filepath.Join("..", "..", "..", "charts", "replicove", "templates", "*.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	files = append(files, filepath.Join("..", "..", "..", "config", "install", "operator.yaml"), filepath.Join("..", "..", "..", "config", "manager", "deployment.yaml"))
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for _, line := range strings.Split(string(data), "\n") {
			if !strings.Contains(line, "chart-path") {
				continue
			}
			arg := strings.Trim(strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "-")), `"'`)
			var paths ChartPaths
			fs := flag.NewFlagSet("operator", flag.ContinueOnError)
			fs.Var(&paths, "chart-path", "")
			if err := fs.Parse([]string{arg}); err != nil || len(paths) > 1 {
				t.Fatalf("%s: %q no longer parses as one chart path: %v", file, arg, err)
			}
		}
	}
}

// Compile-time assertion also catches accidental interface drift in dependencies.
var _ runtimeprovider.Provider = (*Provider)(nil)

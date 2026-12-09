package controller

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	v1alpha1 "github.com/nimeshbuilds/cluster-replica/api/v1alpha1"
	"github.com/nimeshbuilds/cluster-replica/internal/catalog"
	runtimeprovider "github.com/nimeshbuilds/cluster-replica/internal/runtime"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

type fakeProvider struct {
	ensures, deletes     int
	ready                bool
	ensureErr, deleteErr error
	onEnsure             func(runtimeprovider.Request)
}

func (p *fakeProvider) Ensure(_ context.Context, req runtimeprovider.Request) (runtimeprovider.Observation, error) {
	p.ensures++
	if p.onEnsure != nil {
		p.onEnsure(req)
	}
	return runtimeprovider.Observation{Ready: p.ready}, p.ensureErr
}
func (p *fakeProvider) Delete(context.Context, runtimeprovider.Request) error {
	p.deletes++
	return p.deleteErr
}

type fixture struct {
	t   *testing.T
	r   *Reconciler
	p   *fakeProvider
	now time.Time
	key ctrl.Request
}

func setup(t *testing.T) *fixture { return setupProfile(t, catalog.Profile) }

func setupProfile(t *testing.T, profile string) *fixture {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	created := time.Date(2026, 9, 19, 12, 0, 0, 0, time.UTC)
	obj := &v1alpha1.ClusterReplica{
		ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "lab", UID: types.UID("first-uid"), Generation: 1, CreationTimestamp: metav1.NewTime(created)},
		Spec:       v1alpha1.ClusterReplicaSpec{Profile: profile, TTL: "1h", CleanupPolicy: "HelmReleaseOnly"},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(obj).WithObjects(obj).Build()
	f := &fixture{t: t, p: &fakeProvider{}, now: created.Add(time.Minute), key: ctrl.Request{NamespacedName: client.ObjectKeyFromObject(obj)}}
	f.r = &Reconciler{Client: c, Provider: f.p, Namespace: "lab", Now: func() time.Time { return f.now }}
	return f
}
func (f *fixture) get() *v1alpha1.ClusterReplica {
	f.t.Helper()
	obj := &v1alpha1.ClusterReplica{}
	if err := f.r.Get(context.Background(), f.key.NamespacedName, obj); err != nil {
		f.t.Fatal(err)
	}
	return obj
}
func (f *fixture) reconcile() ctrl.Result {
	f.t.Helper()
	result, err := f.r.Reconcile(context.Background(), f.key)
	if err != nil {
		f.t.Fatal(err)
	}
	return result
}
func (f *fixture) initialized() { f.reconcile(); f.reconcile() }

func TestPersistIdentityAndFinalizerBeforeAnyInstallation(t *testing.T) {
	f := setup(t)
	f.p.onEnsure = func(req runtimeprovider.Request) {
		stored := f.get()
		if !controllerutil.ContainsFinalizer(stored, Finalizer) || stored.Status.Runtime == nil || *stored.Status.Runtime != req.Reference {
			t.Fatal("side effect preceded durable identity/finalizer")
		}
	}
	f.initialized()
	if f.p.ensures != 0 {
		t.Fatal("installed before resolution was persisted")
	}
	f.reconcile()
	if f.p.ensures != 1 {
		t.Fatal("expected install")
	}
	if got := f.get().Status.ExpiresAt.Time; !got.Equal(f.get().CreationTimestamp.Add(time.Hour)) {
		t.Fatal("TTL moved away from creation time")
	}
}

func TestRestartDoesNotExtendLifetimeOrChangeRelease(t *testing.T) {
	f := setup(t)
	f.initialized()
	original := *f.get().Status.Runtime
	f.now = f.now.Add(58 * time.Minute)
	f.r = &Reconciler{Client: f.r.Client, Provider: f.p, Namespace: "lab", Now: func() time.Time { return f.now }}
	f.p.ready = true
	f.reconcile()
	if *f.get().Status.Runtime != original || f.get().Status.Phase != "RuntimeReady" {
		t.Fatal("restart lost resolved runtime")
	}
	f.now = f.get().CreationTimestamp.Add(time.Hour)
	f.reconcile()
	if f.p.deletes != 1 || f.get().Status.Phase != "Expired" {
		t.Fatal("request failed to expire at original deadline")
	}
	before := f.p.ensures
	f.reconcile()
	if f.p.ensures != before {
		t.Fatal("expired request was resurrected")
	}
}

func TestExpiredBeforeFirstReconcileNeverInstalls(t *testing.T) {
	f := setup(t)
	f.now = f.now.Add(2 * time.Hour)
	f.reconcile()
	if f.p.ensures != 0 || f.p.deletes != 0 || f.get().Status.Phase != "Expired" {
		t.Fatal("stale request provisioned a new runtime")
	}
}

func TestCleanupFailureKeepsFinalizerAndRetries(t *testing.T) {
	f := setup(t)
	f.initialized()
	if err := f.r.Delete(context.Background(), f.get()); err != nil {
		t.Fatal(err)
	}
	f.p.deleteErr = errors.New("API unavailable")
	result := f.reconcile()
	if !controllerutil.ContainsFinalizer(f.get(), Finalizer) || result.RequeueAfter == 0 {
		t.Fatal("failed cleanup dropped its finalizer or retry")
	}
	f.p.deleteErr = nil
	f.reconcile()
	err := f.r.Get(context.Background(), f.key.NamespacedName, &v1alpha1.ClusterReplica{})
	if !apierrors.IsNotFound(err) {
		t.Fatalf("expected finalized deletion, got %v", err)
	}
	if f.p.ensures != 0 {
		t.Fatal("deletion tried to provision")
	}
}

func TestExpiryCleanupFailureCannotReportExpired(t *testing.T) {
	f := setup(t)
	f.initialized()
	f.now = f.now.Add(2 * time.Hour)
	f.p.deleteErr = runtimeprovider.ErrOwnership
	f.reconcile()
	if f.get().Status.Phase == "Expired" {
		t.Fatal("claimed expiry completed despite ownership conflict")
	}
	f.p.deleteErr = nil
	f.reconcile()
	if f.get().Status.Phase != "Expired" {
		t.Fatal("cleanup did not recover")
	}
}

func TestRuntimeErrorsDoNotExposeSecretMaterial(t *testing.T) {
	f := setup(t)
	f.initialized()
	f.p.ensureErr = errors.New("password=SUPER_SECRET https://user:password@host")
	f.reconcile()
	obj := f.get()
	if obj.Status.Phase != "Blocked" {
		t.Fatal("failed runtime reported success")
	}
	for _, c := range obj.Status.Conditions {
		if strings.Contains(c.Message, "SUPER_SECRET") || strings.Contains(c.Message, "https://") {
			t.Fatal("raw provider error leaked")
		}
	}
}

func TestNamespaceBoundaryAndMissingResource(t *testing.T) {
	f := setup(t)
	f.r.Namespace = "different"
	f.reconcile()
	if len(f.get().Finalizers) != 0 || f.p.ensures != 0 {
		t.Fatal("touched request outside grant")
	}
	f.r.Namespace = "lab"
	f.key.Name = "missing"
	f.reconcile()
}

func TestTamperedReleaseIdentityBlocksProvisionAndDeletion(t *testing.T) {
	f := setup(t)
	f.initialized()
	obj := f.get()
	obj.Status.Runtime.ReleaseName = "someone-elses-cluster"
	if err := f.r.Status().Update(context.Background(), obj); err != nil {
		t.Fatal(err)
	}
	f.reconcile()
	f.now = f.now.Add(2 * time.Hour)
	f.reconcile()
	if f.p.ensures != 0 || f.p.deletes != 0 {
		t.Fatal("acted on unrelated runtime identity")
	}
}

func TestCleanupDoesNotRequireCurrentChartProfile(t *testing.T) {
	f := setup(t)
	f.initialized()
	obj := f.get()
	obj.Status.Runtime.ChartVersion = "old-unavailable-chart"
	if err := f.r.Status().Update(context.Background(), obj); err != nil {
		t.Fatal(err)
	}
	f.now = f.now.Add(2 * time.Hour)
	f.reconcile()
	if f.p.deletes != 1 {
		t.Fatal("cleanup depended on current catalog availability")
	}
}

func runtimeReadyReason(obj *v1alpha1.ClusterReplica) string {
	for _, c := range obj.Status.Conditions {
		if c.Type == "RuntimeReady" {
			return c.Reason
		}
	}
	return ""
}

// golden0371Lab is the runtime reference an alpha.4 operator recorded for the
// lab profile. Literals keep this test independent of the current catalog.
func golden0371Lab(uid string) v1alpha1.RuntimeReference {
	ref := catalog.Resolve(uid)
	return v1alpha1.RuntimeReference{ReleaseName: ref.ReleaseName, Profile: "vcluster-0.37.1-lab", ChartVersion: "0.37.1", ChartSHA256: "afb57fb5f2e3088519ffa9112fa0bfc3543bc3465f86f7e7e655ba30aea0d969", GuestKubernetesVersion: "v1.36.0"}
}

func TestExisting0371ReplicaStaysReadyAfterCatalogGains0378(t *testing.T) {
	f := setup(t)
	f.initialized()
	obj := f.get()
	if *obj.Status.Runtime != golden0371Lab(string(obj.UID)) {
		t.Fatalf("0.37.1 lab replica recorded %+v", *obj.Status.Runtime)
	}
	// Restart with a fresh reconciler, as after an operator upgrade.
	f.r = &Reconciler{Client: f.r.Client, Provider: f.p, Namespace: "lab", Now: func() time.Time { return f.now }}
	var seen []runtimeprovider.Request
	f.p.onEnsure = func(req runtimeprovider.Request) { seen = append(seen, req) }
	f.p.ready = true
	f.reconcile()
	f.reconcile()
	obj = f.get()
	if obj.Status.Phase != "RuntimeReady" || runtimeReadyReason(obj) != "ControlPlaneAvailable" {
		t.Fatalf("existing 0.37.1 replica not ready: phase %s reason %s", obj.Status.Phase, runtimeReadyReason(obj))
	}
	if len(seen) == 0 || seen[len(seen)-1].Reference != golden0371Lab(string(obj.UID)) {
		t.Fatal("provider did not receive the recorded 0.37.1 reference")
	}
}

func TestNew0378LabReplicaProvisionsWithItsOwnPin(t *testing.T) {
	f := setupProfile(t, catalog.Profile0378)
	f.initialized()
	obj := f.get()
	want := v1alpha1.RuntimeReference{ReleaseName: catalog.Resolve(string(obj.UID)).ReleaseName, Profile: "vcluster-0.37.8-lab", ChartVersion: "0.37.8", ChartSHA256: "c61e7d6c148a2a8aa405e48275dd60a302912c251273aa022621dcf2ef323a96", GuestKubernetesVersion: "v1.36.0"}
	if obj.Status.Runtime == nil || *obj.Status.Runtime != want {
		t.Fatalf("0.37.8 lab replica recorded %+v", obj.Status.Runtime)
	}
	f.reconcile()
	if f.p.ensures != 1 || f.get().Status.Phase != "Provisioning" {
		t.Fatalf("0.37.8 lab replica did not install: ensures %d phase %s", f.p.ensures, f.get().Status.Phase)
	}
	f.p.ready = true
	f.reconcile()
	if f.get().Status.Phase != "RuntimeReady" {
		t.Fatal("0.37.8 lab replica not ready")
	}
}

func TestCleanupWorksForBothChartVersions(t *testing.T) {
	for _, profile := range []string{catalog.Profile, catalog.Profile0378} {
		t.Run(profile, func(t *testing.T) {
			f := setupProfile(t, profile)
			f.initialized()
			if err := f.r.Delete(context.Background(), f.get()); err != nil {
				t.Fatal(err)
			}
			f.reconcile()
			if f.p.deletes != 1 {
				t.Fatal("cleanup not attempted")
			}
			if err := f.r.Get(context.Background(), f.key.NamespacedName, &v1alpha1.ClusterReplica{}); !apierrors.IsNotFound(err) {
				t.Fatalf("finalizer not released: %v", err)
			}
		})
		t.Run(profile+"/expiry", func(t *testing.T) {
			f := setupProfile(t, profile)
			f.initialized()
			f.now = f.now.Add(2 * time.Hour)
			f.reconcile()
			if f.p.deletes != 1 || f.get().Status.Phase != "Expired" {
				t.Fatal("expiry cleanup failed")
			}
		})
	}
}

// spec is immutable (CEL rule on ClusterReplicaSpec), so a recorded runtime
// whose profile differs from spec can only come from edited status. That was
// already blocked as ProfileMismatch before the catalog had several entries.
func TestRecordedProfileDifferentFromSpecIsBlocked(t *testing.T) {
	for _, recorded := range []string{catalog.Profile0378, catalog.PersistentProfile} {
		t.Run(recorded, func(t *testing.T) {
			f := setup(t)
			f.initialized()
			obj := f.get()
			ref := catalog.ResolveProfile(string(obj.UID), recorded)
			obj.Status.Runtime = &ref
			if err := f.r.Status().Update(context.Background(), obj); err != nil {
				t.Fatal(err)
			}
			f.reconcile()
			obj = f.get()
			if f.p.ensures != 0 || obj.Status.Phase != "Blocked" || runtimeReadyReason(obj) != "ProfileMismatch" {
				t.Fatalf("ensures %d phase %s reason %s", f.p.ensures, obj.Status.Phase, runtimeReadyReason(obj))
			}
		})
	}
}

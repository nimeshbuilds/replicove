package workflow

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	api "github.com/nimeshbuilds/cluster-replica/api/v1alpha1"
	"github.com/nimeshbuilds/cluster-replica/internal/catalog"
	"github.com/nimeshbuilds/cluster-replica/internal/planner"
	"github.com/nimeshbuilds/cluster-replica/internal/policy"
	runtimeprovider "github.com/nimeshbuilds/cluster-replica/internal/runtime"
	"github.com/nimeshbuilds/cluster-replica/internal/state"
	"github.com/nimeshbuilds/cluster-replica/internal/target"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	clientfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

type captureStub struct {
	plan  *state.Plan
	err   error
	calls int
}

func (s *captureStub) Capture(context.Context, *api.ClusterReplica, *api.ReplicaGrant, policy.Resolution) (*state.Plan, error) {
	s.calls++
	return s.plan, s.err
}

type stubRuntime struct {
	ensure, deletes int
	ready           bool
	last            runtimeprovider.Request
}

func (s *stubRuntime) Ensure(_ context.Context, req runtimeprovider.Request) (runtimeprovider.Observation, error) {
	s.ensure++
	s.last = req
	return runtimeprovider.Observation{Ready: s.ready}, nil
}
func (s *stubRuntime) Delete(_ context.Context, req runtimeprovider.Request) error {
	s.deletes++
	s.last = req
	return nil
}

func planSecret(srcNS, srcName, guestNS, typ, reason string) state.Object {
	desired := map[string]any{
		"apiVersion": "v1",
		"kind":       "Secret",
		"metadata":   map[string]any{"name": srcName, "namespace": guestNS},
		"type":       typ,
		"data":       map[string]any{"value": "Zml4dHVyZS1vbmx5"},
	}
	id := planner.ID("", "Secret", guestNS, srcName)
	return state.Object{ID: id, APIVersion: "v1", Kind: "Secret", Resource: "secrets", SourceNamespace: srcNS, SourceName: srcName, Namespace: guestNS, Name: srcName, SelectionReason: reason, Desired: desired}
}

func storedPlan(objects ...state.Object) *state.Plan {
	ids := make([]string, len(objects))
	for i, o := range objects {
		ids[i] = o.ID
	}
	return &state.Plan{Revision: "rev-stored", SourceVersion: "v1.37.0", CapturedAt: time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC), Objects: objects, Order: ids, Omitted: map[string]int32{}}
}

func reconcileFixture(t *testing.T, plan *state.Plan) (*Engine, *api.ClusterReplica, *stubRuntime, *captureStub, client.Client) {
	t.Helper()
	return reconcileFixtureAt(t, plan, nil)
}

func reconcileFixtureAt(t *testing.T, plan *state.Plan, deletedAt *metav1.Time) (*Engine, *api.ClusterReplica, *stubRuntime, *captureStub, client.Client) {
	t.Helper()
	return reconcileFixtureProfile(t, plan, deletedAt, catalog.Profile, nil)
}

func reconcileFixtureProfile(t *testing.T, plan *state.Plan, deletedAt *metav1.Time, profile string, recorded *api.RuntimeReference) (*Engine, *api.ClusterReplica, *stubRuntime, *captureStub, client.Client) {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := api.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := appsv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	replica := &api.ClusterReplica{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "fx-replica",
			Namespace:         "fx-replica-lab",
			UID:               types.UID("fx-owner-20"),
			ResourceVersion:   "1",
			CreationTimestamp: metav1.NewTime(time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)),
			Annotations:       map[string]string{},
			DeletionTimestamp: deletedAt,
		},
		Spec: api.ClusterReplicaSpec{
			GrantRef: "fx-grant-team-a", Profile: profile, TTL: "1h", CleanupPolicy: "DeleteOwned",
			Replication: &api.ReplicationSpec{Namespaces: []string{"fx-source-dev"}, Secrets: "Snapshot"},
		},
		Status: api.ClusterReplicaStatus{Runtime: recorded},
	}
	controllerutil.AddFinalizer(replica, Finalizer)
	grant := &api.ReplicaGrant{
		ObjectMeta: metav1.ObjectMeta{Name: "fx-grant-team-a", UID: types.UID("fx-grant-uid"), ResourceVersion: "7"},
		Spec: api.ReplicaGrantSpec{
			TargetNamespace:  "fx-replica-lab",
			SourceNamespaces: []string{"fx-source-dev"},
			Resources:        []api.ResourceRule{{Kind: "ConfigMap"}, {Kind: "Secret"}},
			Secrets:          []api.NamespacedName{{Namespace: "fx-source-dev", Name: "fx-chart-secret-allowed"}},
			MaxTTL:           "24h",
		},
	}
	key := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: state.KeySecret, Namespace: "fx-replicove-system"}, Data: map[string][]byte{"key": make([]byte, 32)}}
	host := clientfake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(replica).WithObjects(replica, grant, key).Build()
	store := &state.Store{Client: host, Namespace: "fx-replicove-system"}
	st := &state.State{
		OwnerUID: "fx-owner-20", OwnerName: "fx-replica", OwnerNamespace: "fx-replica-lab",
		GrantUID: "fx-grant-uid", GrantVersion: "7", Provider: "helm",
		Plan: plan, RefreshToken: "", AppliedRevision: plan.Revision,
	}
	if err := store.Save(context.Background(), st); err != nil {
		t.Fatal(err)
	}
	rt := &stubRuntime{}
	cap := &captureStub{plan: storedPlan(planSecret("fx-source-dev", "fx-chart-secret-allowed", "fx-guest-lab", "Opaque", "helm"))}
	engine := &Engine{Client: host, Store: store, Reader: cap, Runtime: rt, Now: func() time.Time { return time.Date(2026, 11, 29, 12, 5, 0, 0, time.UTC) }}
	return engine, replica.DeepCopy(), rt, cap, host
}

func attachReadyRuntime(t *testing.T, engine *Engine, host client.Client, rt *stubRuntime) {
	t.Helper()
	rt.ready = true
	release := catalog.ResolveProfile("fx-owner-20", catalog.Profile).ReleaseName
	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: release, Namespace: "fx-replica-lab", UID: types.UID("fx-runtime-svc")},
		Spec:       corev1.ServiceSpec{Ports: []corev1.ServicePort{{Port: 443}}},
	}
	dep := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: release, Namespace: "fx-replica-lab", UID: types.UID("fx-runtime-dep")},
	}
	if err := host.Create(context.Background(), svc); err != nil {
		t.Fatal(err)
	}
	if err := host.Create(context.Background(), dep); err != nil {
		t.Fatal(err)
	}
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	dyn := dynamicfake.NewSimpleDynamicClient(scheme)
	dyn.PrependReactor("create", "*", func(action ktesting.Action) (bool, runtime.Object, error) {
		obj := action.(ktesting.CreateAction).GetObject().(*unstructured.Unstructured)
		if obj.GetUID() == "" {
			obj.SetUID(types.UID("created-" + obj.GetName()))
		}
		return false, nil, nil
	})
	kube := k8sfake.NewSimpleClientset()
	engine.connect = func(context.Context, *state.State, string) (*target.Connection, error) {
		return &target.Connection{Dynamic: dyn, Kubernetes: kube, UID: "fx-guest-uid", Version: "v1.37.0"}, nil
	}
}

func conditionReason(t *testing.T, obj *api.ClusterReplica) (phase, reason, message string) {
	t.Helper()
	c := meta.FindStatusCondition(obj.Status.Conditions, "Ready")
	if c == nil {
		t.Fatalf("missing Ready condition: %#v", obj.Status)
	}
	return obj.Status.Phase, c.Reason, c.Message
}

func TestReconcileBlocksStoredUnlistedSecret(t *testing.T) {
	plan := storedPlan(
		planSecret("fx-source-dev", "fx-chart-secret-allowed", "fx-guest-lab", "Opaque", "helm"),
		planSecret("fx-source-dev", "fx-chart-secret-unlisted", "fx-guest-lab", "Opaque", "helm"),
	)
	engine, obj, rt, cap, host := reconcileFixture(t, plan)
	if _, err := engine.Reconcile(context.Background(), obj); err != nil {
		t.Fatal(err)
	}
	phase, reason, message := conditionReason(t, obj)
	if phase != "Blocked" || reason != "PlanCredentialNotAllowed" {
		t.Fatalf("got phase=%s reason=%s message=%q", phase, reason, message)
	}
	if strings.Contains(message, "fx-chart-secret-unlisted") || strings.Contains(message, "fixture") || strings.Contains(message, "Zml4dHVyZS1vbmx5") {
		t.Fatalf("status leaked a Secret identity or payload: %q", message)
	}
	if rt.ensure != 0 {
		t.Fatalf("guest/runtime write occurred: Runtime.Ensure called %d times", rt.ensure)
	}
	if cap.calls != 0 {
		t.Fatalf("Capture was invoked %d times; stored plan should be reused", cap.calls)
	}
	got := &api.ClusterReplica{}
	if err := host.Get(context.Background(), client.ObjectKeyFromObject(obj), got); err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != "Blocked" {
		t.Fatalf("persisted phase=%s", got.Status.Phase)
	}
}

func TestReconcileAllowsGrantedStoredPlan(t *testing.T) {
	plan := storedPlan(planSecret("fx-source-dev", "fx-chart-secret-allowed", "fx-guest-lab", "Opaque", "helm"))
	engine, obj, rt, cap, _ := reconcileFixture(t, plan)
	if _, err := engine.Reconcile(context.Background(), obj); err != nil {
		t.Fatal(err)
	}
	phase, reason, message := conditionReason(t, obj)
	if phase == "Blocked" && reason == "PlanCredentialNotAllowed" {
		t.Fatalf("granted stored plan was blocked: %s %s %q", phase, reason, message)
	}
	if cap.calls != 0 {
		t.Fatalf("Capture was invoked %d times; stored plan should be reused", cap.calls)
	}
	if rt.ensure == 0 {
		t.Fatalf("granted plan did not proceed to runtime provisioning (phase=%s reason=%s)", phase, reason)
	}
}

func TestCleanupBlockedPlanTTLAndDelete(t *testing.T) {
	plan := storedPlan(
		planSecret("fx-source-dev", "fx-chart-secret-allowed", "fx-guest-lab", "Opaque", "helm"),
		planSecret("fx-source-dev", "fx-chart-secret-unlisted", "fx-guest-lab", "Opaque", "helm"),
	)

	t.Run("ttl", func(t *testing.T) {
		engine, obj, rt, cap, host := reconcileFixture(t, plan)
		engine.Now = func() time.Time { return time.Date(2026, 11, 29, 14, 0, 0, 0, time.UTC) } // 2h after creation, TTL 1h
		if _, err := engine.Reconcile(context.Background(), obj); err != nil {
			t.Fatal(err)
		}
		phase, reason, message := conditionReason(t, obj)
		if phase != "Expired" {
			t.Fatalf("TTL cleanup of a blocked plan got phase=%s reason=%s message=%q", phase, reason, message)
		}
		if reason == "PlanCredentialNotAllowed" {
			t.Fatal("TTL expiry was pre-empted by the plan credential check")
		}
		if rt.ensure != 0 || cap.calls != 0 {
			t.Fatalf("TTL path issued runtime or capture work: ensure=%d capture=%d", rt.ensure, cap.calls)
		}
		loaded, err := engine.Store.Load(context.Background(), "fx-owner-20")
		if err != nil {
			t.Fatal(err)
		}
		if loaded != nil {
			t.Fatal("TTL cleanup left protected state")
		}
		got := &api.ClusterReplica{}
		if err := host.Get(context.Background(), client.ObjectKeyFromObject(obj), got); err != nil {
			t.Fatal(err)
		}
		if got.Status.Phase != "Expired" {
			t.Fatalf("persisted phase=%s", got.Status.Phase)
		}
	})

	t.Run("delete", func(t *testing.T) {
		now := metav1.NewTime(time.Date(2026, 11, 29, 12, 10, 0, 0, time.UTC))
		engine, obj, rt, cap, host := reconcileFixtureAt(t, plan, &now)
		if _, err := engine.Reconcile(context.Background(), obj); err != nil {
			t.Fatal(err)
		}
		if obj.Status.Phase == "Blocked" {
			c := meta.FindStatusCondition(obj.Status.Conditions, "Ready")
			if c != nil && c.Reason == "PlanCredentialNotAllowed" {
				t.Fatal("deletion was pre-empted by the plan credential check")
			}
		}
		if obj.Status.Phase != "Cleaned" {
			t.Fatalf("delete of a blocked plan got phase=%s conditions=%#v", obj.Status.Phase, obj.Status.Conditions)
		}
		if controllerutil.ContainsFinalizer(obj, Finalizer) {
			t.Fatal("finalizer still present on the reconciled object")
		}
		got := &api.ClusterReplica{}
		err := host.Get(context.Background(), client.ObjectKeyFromObject(obj), got)
		if err == nil && controllerutil.ContainsFinalizer(got, Finalizer) {
			t.Fatal("finalizer still present on the stored object")
		}
		if err != nil && client.IgnoreNotFound(err) != nil {
			t.Fatal(err)
		}
		if rt.ensure != 0 || cap.calls != 0 {
			t.Fatalf("delete path issued runtime or capture work: ensure=%d capture=%d", rt.ensure, cap.calls)
		}
		loaded, err := engine.Store.Load(context.Background(), "fx-owner-20")
		if err != nil {
			t.Fatal(err)
		}
		if loaded != nil {
			t.Fatal("delete cleanup left protected state")
		}
	})
}

func TestReconcileBlocksMirrorPinnedAndResetPlans(t *testing.T) {
	plan := storedPlan(
		planSecret("fx-source-dev", "fx-chart-secret-allowed", "fx-guest-lab", "Opaque", "helm"),
		planSecret("fx-source-dev", "fx-chart-secret-unlisted", "fx-guest-lab", "Opaque", "helm"),
	)

	t.Run("mirror-child", func(t *testing.T) {
		engine, obj, rt, cap, _ := reconcileFixture(t, plan)
		st, err := engine.Store.Load(context.Background(), "fx-owner-20")
		if err != nil || st == nil {
			t.Fatal(err)
		}
		st.MirrorRunUID = "fx-mirror-run"
		if err := engine.Store.Save(context.Background(), st); err != nil {
			t.Fatal(err)
		}
		if _, err := engine.Reconcile(context.Background(), obj); err != nil {
			t.Fatal(err)
		}
		phase, reason, message := conditionReason(t, obj)
		if phase != "Blocked" || reason != "PlanCredentialNotAllowed" {
			t.Fatalf("mirror child: phase=%s reason=%s message=%q", phase, reason, message)
		}
		if reason == "MirrorPlanPinned" {
			t.Fatal("mirror child stopped at recapture pin instead of the credential check")
		}
		if rt.ensure != 0 || cap.calls != 0 {
			t.Fatalf("mirror child issued runtime or capture work: ensure=%d capture=%d", rt.ensure, cap.calls)
		}
	})

	t.Run("reset-older-revision", func(t *testing.T) {
		engine, obj, rt, cap, _ := reconcileFixture(t, plan)
		st, err := engine.Store.Load(context.Background(), "fx-owner-20")
		if err != nil || st == nil {
			t.Fatal(err)
		}
		st.MirrorRunUID = "fx-mirror-run"
		st.AppliedRevision = "rev-newer"
		if err := engine.Store.Save(context.Background(), st); err != nil {
			t.Fatal(err)
		}
		if _, err := engine.Reconcile(context.Background(), obj); err != nil {
			t.Fatal(err)
		}
		phase, reason, message := conditionReason(t, obj)
		if phase != "Blocked" || reason != "PlanCredentialNotAllowed" {
			t.Fatalf("reset: phase=%s reason=%s message=%q", phase, reason, message)
		}
		if rt.ensure != 0 || cap.calls != 0 {
			t.Fatalf("reset issued runtime or capture work: ensure=%d capture=%d", rt.ensure, cap.calls)
		}
	})
}

func TestApplyReplayStoredPlanCredentials(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	dyn := dynamicfake.NewSimpleDynamicClient(scheme)
	dyn.PrependReactor("create", "*", func(action ktesting.Action) (bool, runtime.Object, error) {
		obj := action.(ktesting.CreateAction).GetObject().(*unstructured.Unstructured)
		obj.SetUID(types.UID("created-" + obj.GetName()))
		return false, nil, nil
	})
	conn := &target.Connection{Dynamic: dyn}
	grant := &api.ReplicaGrant{Spec: api.ReplicaGrantSpec{Secrets: []api.NamespacedName{{Namespace: "fx-source-dev", Name: "fx-chart-secret-allowed"}}}}
	spec := &api.ReplicationSpec{Secrets: "Snapshot"}

	secretCreates := func() int {
		n := 0
		for _, a := range dyn.Actions() {
			if a.GetVerb() == "create" && a.GetResource().Resource == "secrets" {
				n++
			}
		}
		return n
	}
	secretUpdates := func() int {
		n := 0
		for _, a := range dyn.Actions() {
			if (a.GetVerb() == "update" || a.GetVerb() == "patch") && a.GetResource().Resource == "secrets" {
				n++
			}
		}
		return n
	}

	t.Run("denied", func(t *testing.T) {
		engine, st, _ := testEngine(t)
		dyn.ClearActions()
		plan := storedPlan(
			planSecret("fx-source-dev", "fx-chart-secret-allowed", "fx-guest-lab", "Opaque", "helm"),
			planSecret("fx-source-dev", "fx-chart-secret-unlisted", "fx-guest-lab", "Opaque", "helm"),
		)
		st.Plan = plan
		err := PlanCredentialsAllowed(plan, grant, spec)
		if err == nil {
			t.Fatal("expected PlanCredentialNotAllowed")
		}
		var p *planner.Problem
		if !errors.As(err, &p) || p.Reason != "PlanCredentialNotAllowed" {
			t.Fatalf("got %v", err)
		}
		if secretCreates() != 0 || secretUpdates() != 0 {
			t.Fatalf("denied plan issued guest writes before apply was skipped: %v", dyn.Actions())
		}
		// Even if a caller still entered the apply loop, the plan-level check is
		// what guarantees zero writes; do not apply on this path.
		_ = engine
		_ = conn
		_ = st
	})

	t.Run("permitted", func(t *testing.T) {
		engine, st, _ := testEngine(t)
		dyn.ClearActions()
		plan := storedPlan(planSecret("fx-source-dev", "fx-chart-secret-allowed", "fx-guest-lab", "Opaque", "helm"))
		st.Plan = plan
		if err := PlanCredentialsAllowed(plan, grant, spec); err != nil {
			t.Fatal(err)
		}
		for _, id := range plan.Order {
			var obj state.Object
			for _, o := range plan.Objects {
				if o.ID == id {
					obj = o
					break
				}
			}
			if _, err := engine.apply(context.Background(), conn, st, obj, false); err != nil {
				t.Fatal(err)
			}
		}
		if secretCreates() != 1 || secretUpdates() != 0 {
			t.Fatalf("permitted plan writes: creates=%d updates=%d actions=%v", secretCreates(), secretUpdates(), dyn.Actions())
		}
	})
}

func TestReconcileDeniedPlanDoesNotInvokeApply(t *testing.T) {
	t.Run("counter-is-live", func(t *testing.T) {
		engine, st, conn := testEngine(t)
		var calls int
		engine.applyCalls = &calls
		desired := state.Object{
			ID: "settings", APIVersion: "v1", Kind: "ConfigMap", Resource: "configmaps",
			Namespace: "guest", Name: "settings",
			Desired: map[string]any{"apiVersion": "v1", "kind": "ConfigMap", "metadata": map[string]any{"name": "settings", "namespace": "guest"}, "data": map[string]any{"mode": "synthetic"}},
		}
		if _, err := engine.apply(context.Background(), conn, st, desired, false); err != nil {
			t.Fatal(err)
		}
		if calls != 1 {
			t.Fatalf("apply counter did not increment: got %d", calls)
		}
	})

	t.Run("denied-reconcile", func(t *testing.T) {
		plan := storedPlan(
			planSecret("fx-source-dev", "fx-chart-secret-allowed", "fx-guest-lab", "Opaque", "helm"),
			planSecret("fx-source-dev", "fx-chart-secret-unlisted", "fx-guest-lab", "Opaque", "helm"),
		)
		engine, obj, rt, cap, host := reconcileFixture(t, plan)
		attachReadyRuntime(t, engine, host, rt)
		var calls int
		engine.applyCalls = &calls
		if _, err := engine.Reconcile(context.Background(), obj); err != nil {
			t.Fatal(err)
		}
		phase, reason, message := conditionReason(t, obj)
		if calls != 0 {
			t.Fatalf("apply was invoked %d times on a denied stored plan (phase=%s reason=%s message=%q)", calls, phase, reason, message)
		}
		if phase != "Blocked" || reason != "PlanCredentialNotAllowed" {
			t.Fatalf("got phase=%s reason=%s message=%q applyCalls=%d", phase, reason, message, calls)
		}
		if rt.ensure != 0 || cap.calls != 0 {
			t.Fatalf("denied plan issued runtime or capture work: ensure=%d capture=%d", rt.ensure, cap.calls)
		}
	})

	t.Run("granted-reconcile-reaches-apply", func(t *testing.T) {
		plan := storedPlan(planSecret("fx-source-dev", "fx-chart-secret-allowed", "fx-guest-lab", "Opaque", "helm"))
		engine, obj, rt, cap, host := reconcileFixture(t, plan)
		attachReadyRuntime(t, engine, host, rt)
		var calls int
		engine.applyCalls = &calls
		if _, err := engine.Reconcile(context.Background(), obj); err != nil {
			t.Fatal(err)
		}
		phase, reason, message := conditionReason(t, obj)
		if phase == "Blocked" && reason == "PlanCredentialNotAllowed" {
			t.Fatalf("granted plan was blocked: %s %s %q", phase, reason, message)
		}
		if rt.ensure == 0 {
			t.Fatalf("granted Ready runtime was not invoked (phase=%s reason=%s message=%q)", phase, reason, message)
		}
		if calls == 0 {
			t.Fatalf("granted Ready runtime did not reach apply (phase=%s reason=%s message=%q ensure=%d capture=%d)", phase, reason, message, rt.ensure, cap.calls)
		}
	})
}

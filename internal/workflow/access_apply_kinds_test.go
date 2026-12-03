package workflow

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	api "github.com/nimeshbuilds/cluster-replica/api/v1alpha1"
	"github.com/nimeshbuilds/cluster-replica/internal/state"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	clientfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

// TestAccessReconcilerApplyInputsAreRBACKinds checks that AccessReconciler
// apply() inputs are only ServiceAccount, ClusterRoleBinding, and
// RoleBinding. A stored-plan Secret on the parent must not be written to
// the guest, including when Provider is "existing" with a MirrorRunUID
// (the RoleBinding branch).
func TestAccessReconcilerApplyInputsAreRBACKinds(t *testing.T) {
	t.Setenv("KUBECONFIG", "/dev/null")
	t.Setenv("KUBEBUILDER_ASSETS", planCredEnvtestBin)
	for _, name := range []string{"kube-apiserver", "etcd"} {
		if _, err := os.Stat(planCredEnvtestBin + "/" + name); err != nil {
			t.Skipf("envtest binary %s missing: %v", name, err)
		}
	}

	root := t.TempDir()
	_, guestCfg := startPlanCredEnvtest(t, "guest", filepath.Join(root, "guest-etcd"), "")
	kubeconfig, err := kubeconfigFromREST(guestCfg)
	if err != nil {
		t.Fatal(err)
	}
	guestKube, err := kubernetes.NewForConfig(guestCfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := guestKube.CoreV1().Namespaces().Create(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "fx-guest-lab"}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}

	t.Run("existing", func(t *testing.T) {
		assertAccessApplyKinds(t, guestKube, kubeconfig, accessKindsFixture{
			accessUID:          "fx-access-kinds-uid-0001",
			requireRoleBinding: false,
		})
	})
	t.Run("existing-mirror", func(t *testing.T) {
		// MirrorRunUID + Provider "existing" must actually enter the
		// RoleBinding branch: a RoleBinding for this session in
		// fx-guest-lab is required, otherwise the branch was skipped.
		assertAccessApplyKinds(t, guestKube, kubeconfig, accessKindsFixture{
			accessUID:          "fx-access-kinds-uid-0002",
			mirror:             true,
			requireRoleBinding: true,
		})
	})
}

type accessKindsFixture struct {
	accessUID          string
	mirror             bool
	requireRoleBinding bool
}

func assertAccessApplyKinds(t *testing.T, guestKube kubernetes.Interface, kubeconfig []byte, fx accessKindsFixture) {
	t.Helper()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{corev1.AddToScheme, rbacv1.AddToScheme, api.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}

	now := time.Now()
	replicaUID := types.UID("fx-replica-access-uid-" + fx.accessUID)
	accessUID := types.UID(fx.accessUID)
	grantUID := types.UID("fx-grant-access-uid-0001")
	replica := &api.ClusterReplica{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "fx-replica",
			Namespace:       "fx-replica-lab",
			UID:             replicaUID,
			ResourceVersion: "1",
		},
		Spec: api.ClusterReplicaSpec{
			GrantRef: "fx-grant-team-a",
		},
		Status: api.ClusterReplicaStatus{
			Phase:     "Ready",
			ExpiresAt: &metav1.Time{Time: now.Add(2 * time.Hour)},
		},
	}
	grant := &api.ReplicaGrant{
		ObjectMeta: metav1.ObjectMeta{Name: "fx-grant-team-a", UID: grantUID, ResourceVersion: "11"},
		Spec: api.ReplicaGrantSpec{
			TargetNamespace:  "fx-replica-lab",
			SourceNamespaces: []string{"fx-source-dev"},
			Resources:        []api.ResourceRule{{Kind: "ConfigMap"}},
			AccessRoles:      []string{"viewer"},
			MaxAccessSeconds: 900,
		},
	}
	access := &api.ReplicaAccess{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "fx-access-session",
			Namespace:         "fx-replica-lab",
			UID:               accessUID,
			ResourceVersion:   "1",
			CreationTimestamp: metav1.NewTime(now),
		},
		Spec: api.ReplicaAccessSpec{
			ReplicaName:     "fx-replica",
			ReplicaUID:      string(replicaUID),
			Role:            "viewer",
			DurationSeconds: 900,
		},
	}
	controllerutil.AddFinalizer(access, AccessFinalizer)
	key := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: state.KeySecret, Namespace: "fx-replicove-system"}, Data: map[string][]byte{"key": make([]byte, 32)}}
	kubeSys := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "kube-system", UID: types.UID("host-kube-system-uid")}}
	targetSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "fx-guest-kubeconfig", Namespace: "fx-replicove-system"},
		Data:       map[string][]byte{"config": kubeconfig},
	}

	host := clientfake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&api.ClusterReplica{}, &api.ReplicaAccess{}).
		WithObjects(replica, grant, access, key, kubeSys, targetSecret).
		Build()
	store := &state.Store{Client: host, Namespace: "fx-replicove-system"}
	leaked := planSecret("fx-source-dev", "fx-plan-secret-must-not-apply", "fx-guest-lab", "Opaque", "helm")
	parent := &state.State{
		OwnerUID:              string(replicaUID),
		OwnerName:             replica.Name,
		OwnerNamespace:        replica.Namespace,
		GrantUID:              string(grantUID),
		GrantVersion:          "11",
		Provider:              "existing",
		TargetSecretNamespace: "fx-replicove-system",
		TargetSecretName:      "fx-guest-kubeconfig",
		Plan:                  storedPlan(leaked),
	}
	if fx.mirror {
		parent.MirrorRunUID = "fx-mirror-run-uid-0001"
		for _, extra := range []*state.State{
			{OwnerUID: "fx-mirror-run-uid-0001", OwnerName: "fx-mirror-run", OwnerNamespace: "fx-replica-lab", MirrorRun: &state.MirrorRun{MirrorUID: "fx-mirror-uid-0001", Phase: "Ready"}},
			{OwnerUID: "fx-mirror-uid-0001", OwnerName: "fx-mirror", OwnerNamespace: "fx-replica-lab", Mirror: &state.Mirror{ExpiresAt: now.Add(2 * time.Hour), ActiveUID: "fx-mirror-run-uid-0001"}},
		} {
			if err := store.Save(context.Background(), extra); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := store.Save(context.Background(), parent); err != nil {
		t.Fatal(err)
	}

	var calls int
	engine := &Engine{Client: host, Store: store, applyCalls: &calls}
	r := &AccessReconciler{Engine: engine, Namespace: "fx-replica-lab"}
	_, recErr := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: access.Namespace, Name: access.Name}})
	got := &api.ReplicaAccess{}
	if err := host.Get(context.Background(), client.ObjectKey{Namespace: access.Namespace, Name: access.Name}, got); err != nil {
		t.Fatal(err)
	}
	t.Logf("access kinds: phase=%s applyCalls=%d recErr=%v conditions=%v", got.Status.Phase, calls, recErr, got.Status.Conditions)
	if got.Status.Phase == "Pending" && accessConditionReason(got) == "TargetUnavailable" {
		t.Fatalf("Connect failed, apply loop was not reached: phase=%s reason=%s recErr=%v", got.Status.Phase, accessConditionReason(got), recErr)
	}
	if calls == 0 {
		t.Fatalf("apply was not invoked; cannot inspect apply kinds (phase=%s reason=%s recErr=%v)", got.Status.Phase, accessConditionReason(got), recErr)
	}

	ctx := context.Background()
	secret, secretErr := guestKube.CoreV1().Secrets("fx-guest-lab").Get(ctx, "fx-plan-secret-must-not-apply", metav1.GetOptions{})
	if secretErr == nil {
		t.Fatalf("stored-plan Secret was written to the guest: %s/%s type=%s", secret.Namespace, secret.Name, secret.Type)
	}
	if !apierrors.IsNotFound(secretErr) {
		t.Fatalf("guest Secret get: %v", secretErr)
	}
	// Do not only look up the session RBAC names: any leftover plan Secret
	// in the guest namespace is a failure, even under a different name.
	secrets, err := guestKube.CoreV1().Secrets("fx-guest-lab").List(ctx, metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range secrets.Items {
		t.Errorf("unexpected Secret in guest namespace: %s/%s type=%s", s.Namespace, s.Name, s.Type)
	}

	session := AccessName(string(accessUID))
	allowed := map[string]struct{}{"ServiceAccount": {}, "ClusterRoleBinding": {}, "RoleBinding": {}}
	var kinds []string
	var haveRB bool
	sas, err := guestKube.CoreV1().ServiceAccounts("default").List(ctx, metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, sa := range sas.Items {
		if sa.Name == session {
			kinds = append(kinds, "ServiceAccount")
		}
	}
	crbs, err := guestKube.RbacV1().ClusterRoleBindings().List(ctx, metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, crb := range crbs.Items {
		if crb.Name == session {
			kinds = append(kinds, "ClusterRoleBinding")
		}
	}
	rbs, err := guestKube.RbacV1().RoleBindings("fx-guest-lab").List(ctx, metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, rb := range rbs.Items {
		if rb.Name == session {
			kinds = append(kinds, "RoleBinding")
			haveRB = true
		}
	}
	t.Logf("guest access objects: %v applyCalls=%d session=%s", kinds, calls, session)
	for _, k := range kinds {
		if _, ok := allowed[k]; !ok {
			t.Errorf("unexpected applied kind %s", k)
		}
	}
	if fx.requireRoleBinding && !haveRB {
		t.Fatalf("expected RoleBinding %s in fx-guest-lab (mirror+existing branch did not run)", session)
	}
}

func accessConditionReason(a *api.ReplicaAccess) string {
	for _, c := range a.Status.Conditions {
		if c.Type == "Ready" {
			return c.Reason
		}
	}
	return ""
}

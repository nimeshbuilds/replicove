package workflow

import (
	"context"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	api "github.com/nimeshbuilds/cluster-replica/api/v1alpha1"
	"github.com/nimeshbuilds/cluster-replica/internal/catalog"
	"github.com/nimeshbuilds/cluster-replica/internal/planner"
	"github.com/nimeshbuilds/cluster-replica/internal/state"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

var planCredEnvtestBin = os.Getenv("KUBEBUILDER_ASSETS")

func planCredRequireAssets(t *testing.T) string {
	t.Helper()
	dir := os.Getenv("KUBEBUILDER_ASSETS")
	if dir == "" {
		t.Skip("KUBEBUILDER_ASSETS is unset")
	}
	return dir
}

func planCredFreePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	return port
}

func planCredPgrep(name string) (pids []string, listing string, err error) {
	out, err := exec.Command("pgrep", "-a", "-x", name).CombinedOutput()
	listing = strings.TrimSpace(string(out))
	if err != nil {
		if exit, ok := err.(*exec.ExitError); ok && exit.ExitCode() == 1 && listing == "" {
			return nil, "", nil
		}
		return nil, listing, fmt.Errorf("pgrep %s: %w (%s)", name, err, listing)
	}
	for _, line := range strings.Split(listing, "\n") {
		fields := strings.Fields(line)
		if len(fields) > 0 {
			pids = append(pids, fields[0])
		}
	}
	return pids, listing, nil
}

func planCredNewPIDs(before, after []string) []string {
	seen := map[string]struct{}{}
	for _, p := range before {
		seen[p] = struct{}{}
	}
	var out []string
	for _, p := range after {
		if _, ok := seen[p]; !ok {
			out = append(out, p)
		}
	}
	return out
}

func startPlanCredEnvtest(t *testing.T, name, dataDir, crdDir string) (*envtest.Environment, *rest.Config) {
	t.Helper()
	assets := planCredRequireAssets(t)
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		t.Fatal(err)
	}
	useExisting := false
	env := &envtest.Environment{
		UseExistingCluster:       &useExisting,
		BinaryAssetsDirectory:    assets,
		CRDDirectoryPaths:        nil,
		ControlPlaneStartTimeout: 60 * time.Second,
		ControlPlaneStopTimeout:  30 * time.Second,
		ControlPlane: envtest.ControlPlane{
			APIServer: &envtest.APIServer{SecureServing: envtest.SecureServing{ListenAddr: envtest.ListenAddr{Address: "127.0.0.1", Port: strconv.Itoa(planCredFreePort(t))}}},
			Etcd: &envtest.Etcd{
				URL:     &url.URL{Scheme: "http", Host: net.JoinHostPort("127.0.0.1", strconv.Itoa(planCredFreePort(t)))},
				DataDir: dataDir,
			},
		},
	}
	if crdDir != "" {
		env.CRDDirectoryPaths = []string{crdDir}
		env.ErrorIfCRDPathMissing = true
	}
	env.ControlPlane.Etcd.Configure().Set("listen-peer-urls", "http://"+net.JoinHostPort("127.0.0.1", strconv.Itoa(planCredFreePort(t))))

	beforeAPI, _, err := planCredPgrep("kube-apiserver")
	if err != nil {
		t.Fatal(err)
	}
	beforeEtcd, _, err := planCredPgrep("etcd")
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := env.Start()
	if err != nil {
		t.Fatalf("envtest %s start: %v", name, err)
	}
	if !strings.Contains(cfg.Host, "127.0.0.1") {
		t.Fatalf("%s apiserver is not loopback: %s", name, cfg.Host)
	}
	afterAPI, _, _ := planCredPgrep("kube-apiserver")
	afterEtcd, _, _ := planCredPgrep("etcd")
	started := append(planCredNewPIDs(beforeAPI, afterAPI), planCredNewPIDs(beforeEtcd, afterEtcd)...)
	t.Logf("envtest %s started host=%s pids=%v", name, cfg.Host, started)
	stopped := false
	t.Cleanup(func() {
		if !stopped {
			if err := env.Stop(); err != nil {
				t.Errorf("envtest %s stop: %v", name, err)
			}
			stopped = true
		}
		time.Sleep(200 * time.Millisecond)
		afterAPI, _, _ := planCredPgrep("kube-apiserver")
		afterEtcd, _, _ := planCredPgrep("etcd")
		left := map[string]struct{}{}
		for _, p := range append(append([]string{}, afterAPI...), afterEtcd...) {
			left[p] = struct{}{}
		}
		for _, pid := range started {
			if _, ok := left[pid]; !ok {
				continue
			}
			cmd, _ := os.ReadFile("/proc/" + pid + "/cmdline")
			if strings.Contains(string(cmd), dataDir) {
				t.Errorf("envtest %s pid %s still running", name, pid)
			} else {
				t.Logf("ignoring leftover pid %s (not this envtest data dir)", pid)
			}
		}
		_ = os.RemoveAll(dataDir)
	})
	return env, cfg
}

func kubeconfigFromREST(cfg *rest.Config) ([]byte, error) {
	config := clientcmdapi.Config{
		APIVersion: "v1", Kind: "Config", CurrentContext: "guest",
		Clusters:  map[string]*clientcmdapi.Cluster{"guest": {Server: cfg.Host, CertificateAuthorityData: cfg.CAData, TLSServerName: cfg.TLSClientConfig.ServerName}},
		Contexts:  map[string]*clientcmdapi.Context{"guest": {Cluster: "guest", AuthInfo: "guest"}},
		AuthInfos: map[string]*clientcmdapi.AuthInfo{"guest": {Token: cfg.BearerToken, ClientCertificateData: cfg.CertData, ClientKeyData: cfg.KeyData}},
	}
	return clientcmd.Write(config)
}

func TestReconcileStoredPlanApplyAndRefresh(t *testing.T) {
	t.Setenv("KUBECONFIG", "/dev/null")
	assets := planCredRequireAssets(t)
	t.Setenv("KUBEBUILDER_ASSETS", assets)
	for _, name := range []string{"kube-apiserver", "etcd"} {
		if _, err := os.Stat(assets + "/" + name); err != nil {
			t.Skipf("envtest binary %s missing: %v", name, err)
		}
	}

	_, thisFile, _, ok := goruntime.Caller(0)
	if !ok {
		t.Fatal("cannot locate test file")
	}
	crdDir := filepath.Clean(filepath.Join(filepath.Dir(thisFile), "..", "..", "config", "crd"))
	root := t.TempDir()
	hostEnv, hostCfg := startPlanCredEnvtest(t, "host", filepath.Join(root, "host-etcd"), crdDir)
	guestEnv, guestCfg := startPlanCredEnvtest(t, "guest", filepath.Join(root, "guest-etcd"), "")
	_ = hostEnv
	_ = guestEnv

	scheme := runtime.NewScheme()
	if err := api.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	host, err := client.New(hostCfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	guestKube, err := kubernetes.NewForConfig(guestCfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, ns := range []string{"fx-replicove-system", "fx-replica-lab"} {
		if _, err := kubernetes.NewForConfigOrDie(hostCfg).CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}, metav1.CreateOptions{}); err != nil {
			t.Fatalf("host ns %s: %v", ns, err)
		}
	}
	if _, err := guestKube.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "fx-guest-lab"}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	guestID, err := guestKube.CoreV1().Namespaces().Get(ctx, "kube-system", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	kc, err := kubeconfigFromREST(guestCfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := host.Create(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "fx-guest-kubeconfig", Namespace: "fx-replicove-system"},
		Data:       map[string][]byte{"config": kc},
	}); err != nil {
		t.Fatal(err)
	}
	if err := host.Create(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: state.KeySecret, Namespace: "fx-replicove-system"},
		Data:       map[string][]byte{"key": make([]byte, 32)},
	}); err != nil {
		t.Fatal(err)
	}

	grant := &api.ReplicaGrant{
		ObjectMeta: metav1.ObjectMeta{Name: "fx-grant-team-a"},
		Spec: api.ReplicaGrantSpec{
			TargetNamespace:  "fx-replica-lab",
			SourceNamespaces: []string{"fx-source-dev"},
			Resources:        []api.ResourceRule{{Kind: "ConfigMap"}, {Kind: "Secret"}},
			Secrets: []api.NamespacedName{
				{Namespace: "fx-source-dev", Name: "fx-chart-secret-allowed"},
				{Namespace: "fx-source-dev", Name: "fx-chart-secret-allowed-refresh"},
			},
			MaxTTL: "24h",
			ExistingTargets: []api.ExistingTarget{{
				Name:             "fx-guest",
				ClusterUID:       string(guestID.UID),
				KubeconfigSecret: api.NamespacedName{Namespace: "fx-replicove-system", Name: "fx-guest-kubeconfig"},
			}},
		},
	}
	if err := host.Create(ctx, grant); err != nil {
		t.Fatal(err)
	}
	if err := host.Get(ctx, client.ObjectKeyFromObject(grant), grant); err != nil {
		t.Fatal(err)
	}

	store := &state.Store{Client: host, Namespace: "fx-replicove-system"}
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return time.Date(2026, 11, 29, 12, 5, 0, 0, time.UTC) }

	t.Run("granted-apply", func(t *testing.T) {
		replica := &api.ClusterReplica{
			ObjectMeta: metav1.ObjectMeta{
				Name: "fx-replica-granted", Namespace: "fx-replica-lab",
				CreationTimestamp: metav1.NewTime(now),
			},
			Spec: api.ClusterReplicaSpec{
				GrantRef: "fx-grant-team-a", Profile: catalog.Profile, TTL: "1h", CleanupPolicy: "DeleteOwned",
				Target:      &api.TargetSpec{Provider: "existing", ExistingRef: "fx-guest"},
				Replication: &api.ReplicationSpec{Namespaces: []string{"fx-source-dev"}, Secrets: "Snapshot", NamespaceMap: map[string]string{"fx-source-dev": "fx-guest-lab"}},
			},
		}
		controllerutil.AddFinalizer(replica, Finalizer)
		if err := host.Create(ctx, replica); err != nil {
			t.Fatal(err)
		}
		if err := host.Get(ctx, client.ObjectKeyFromObject(replica), replica); err != nil {
			t.Fatal(err)
		}
		allowed := planSecret("fx-source-dev", "fx-chart-secret-allowed", "fx-guest-lab", "Opaque", "helm")
		plan := storedPlan(allowed)
		st := &state.State{
			OwnerUID: string(replica.UID), OwnerName: replica.Name, OwnerNamespace: replica.Namespace,
			GrantUID: string(grant.UID), GrantVersion: grant.ResourceVersion, Provider: "existing",
			Plan: plan, TargetSecretNamespace: "fx-replicove-system", TargetSecretName: "fx-guest-kubeconfig",
			TargetClusterUID: string(guestID.UID),
		}
		if err := store.Save(ctx, st); err != nil {
			t.Fatal(err)
		}
		engine := &Engine{Client: host, Store: store, Now: clock}
		if _, err := engine.Reconcile(ctx, replica); err != nil {
			t.Fatal(err)
		}
		if err := host.Get(ctx, client.ObjectKeyFromObject(replica), replica); err != nil {
			t.Fatal(err)
		}
		phase, reason, message := conditionReason(t, replica)
		if phase == "Blocked" && reason == "PlanCredentialNotAllowed" {
			t.Fatalf("granted plan blocked: %s %s %q", phase, reason, message)
		}
		got, err := guestKube.CoreV1().Secrets("fx-guest-lab").Get(ctx, "fx-chart-secret-allowed", metav1.GetOptions{})
		if err != nil {
			t.Fatalf("granted Secret missing after apply: phase=%s reason=%s message=%q err=%v", phase, reason, message, err)
		}
		t.Logf("granted apply: phase=%s reason=%s dest uid=%s (payload not logged)", phase, reason, got.UID)
		if _, err := guestKube.CoreV1().Secrets("fx-guest-lab").Get(ctx, "fx-chart-secret-unlisted", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
			t.Fatalf("unlisted Secret unexpectedly present: %v", err)
		}
		if phase != "Ready" {
			t.Fatalf("expected Ready, got phase=%s reason=%s message=%q", phase, reason, message)
		}
	})

	t.Run("refresh-prunes-unlisted", func(t *testing.T) {
		replica := &api.ClusterReplica{
			ObjectMeta: metav1.ObjectMeta{
				Name: "fx-replica-refresh", Namespace: "fx-replica-lab",
				CreationTimestamp: metav1.NewTime(now),
			},
			Spec: api.ClusterReplicaSpec{
				GrantRef: "fx-grant-team-a", Profile: catalog.Profile, TTL: "1h", CleanupPolicy: "DeleteOwned",
				Target:      &api.TargetSpec{Provider: "existing", ExistingRef: "fx-guest"},
				Replication: &api.ReplicationSpec{Namespaces: []string{"fx-source-dev"}, Secrets: "Snapshot", NamespaceMap: map[string]string{"fx-source-dev": "fx-guest-lab"}},
			},
		}
		controllerutil.AddFinalizer(replica, Finalizer)
		if err := host.Create(ctx, replica); err != nil {
			t.Fatal(err)
		}
		if err := host.Get(ctx, client.ObjectKeyFromObject(replica), replica); err != nil {
			t.Fatal(err)
		}

		owner := string(replica.UID)
		seed := func(name, op string) string {
			t.Helper()
			sec := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name: name, Namespace: "fx-guest-lab",
					Annotations: map[string]string{planner.OwnerAnnotation: owner, planner.OperationAnnotation: op},
				},
				Type: corev1.SecretTypeOpaque,
				Data: map[string][]byte{"value": []byte("fixture-only")},
			}
			created, err := guestKube.CoreV1().Secrets("fx-guest-lab").Create(ctx, sec, metav1.CreateOptions{})
			if err != nil {
				t.Fatal(err)
			}
			return string(created.UID)
		}
		allowedUID := seed("fx-chart-secret-allowed-refresh", "op-allowed")
		unlistedUID := seed("fx-chart-secret-unlisted", "op-unlisted")
		allowed := planSecret("fx-source-dev", "fx-chart-secret-allowed-refresh", "fx-guest-lab", "Opaque", "helm")
		unlisted := planSecret("fx-source-dev", "fx-chart-secret-unlisted", "fx-guest-lab", "Opaque", "helm")
		dirty := storedPlan(allowed, unlisted)
		st := &state.State{
			OwnerUID: owner, OwnerName: replica.Name, OwnerNamespace: replica.Namespace,
			GrantUID: string(grant.UID), GrantVersion: grant.ResourceVersion, Provider: "existing",
			Plan: dirty, AppliedRevision: dirty.Revision, RefreshToken: "",
			TargetSecretNamespace: "fx-replicove-system", TargetSecretName: "fx-guest-kubeconfig",
			TargetClusterUID: string(guestID.UID),
			Entries: []state.Entry{
				{ID: allowed.ID, Type: "object", APIVersion: "v1", Kind: "Secret", Resource: "secrets", Namespace: "fx-guest-lab", Name: "fx-chart-secret-allowed-refresh", UID: allowedUID, OperationID: "op-allowed", Applied: allowed.Desired},
				{ID: unlisted.ID, Type: "object", APIVersion: "v1", Kind: "Secret", Resource: "secrets", Namespace: "fx-guest-lab", Name: "fx-chart-secret-unlisted", UID: unlistedUID, OperationID: "op-unlisted", Applied: unlisted.Desired},
			},
		}
		if err := store.Save(ctx, st); err != nil {
			t.Fatal(err)
		}

		clean := storedPlan(allowed)
		clean.Omitted = map[string]int32{"not-selected": 1}
		clean.Revision = ""
		reader := &captureStub{plan: clean}
		engine := &Engine{Client: host, Store: store, Reader: reader, Now: clock}

		if _, err := engine.Reconcile(ctx, replica); err != nil {
			t.Fatal(err)
		}
		if err := host.Get(ctx, client.ObjectKeyFromObject(replica), replica); err != nil {
			t.Fatal(err)
		}
		phase, reason, message := conditionReason(t, replica)
		if phase != "Blocked" || reason != "PlanCredentialNotAllowed" {
			t.Fatalf("pre-refresh dirty plan: phase=%s reason=%s message=%q", phase, reason, message)
		}
		if _, err := guestKube.CoreV1().Secrets("fx-guest-lab").Get(ctx, "fx-chart-secret-unlisted", metav1.GetOptions{}); err != nil {
			t.Fatalf("unlisted Secret should still be in the guest before refresh: %v", err)
		}
		if reader.calls != 0 {
			t.Fatalf("Capture ran before refresh: %d", reader.calls)
		}

		before := replica.DeepCopy()
		if replica.Annotations == nil {
			replica.Annotations = map[string]string{}
		}
		replica.Annotations[RefreshAnnotation] = "token-2"
		if err := host.Patch(ctx, replica, client.MergeFrom(before)); err != nil {
			t.Fatal(err)
		}
		if err := host.Get(ctx, client.ObjectKeyFromObject(replica), replica); err != nil {
			t.Fatal(err)
		}
		if _, err := engine.Reconcile(ctx, replica); err != nil {
			t.Fatal(err)
		}
		if err := host.Get(ctx, client.ObjectKeyFromObject(replica), replica); err != nil {
			t.Fatal(err)
		}
		// Prune uses foreground deletion. envtest does not run the garbage
		// collector, so the test completes finalizer removal the same way
		// cleanup_entries_test.go does for namespace/PVC finalizers.
		for i := 0; i < 8 && replica.Status.Phase == "Refreshing"; i++ {
			if sec, err := guestKube.CoreV1().Secrets("fx-guest-lab").Get(ctx, "fx-chart-secret-unlisted", metav1.GetOptions{}); err == nil && sec.DeletionTimestamp != nil && len(sec.Finalizers) > 0 {
				t.Logf("completing envtest GC for unlisted Secret finalizers=%v", sec.Finalizers)
				sec.Finalizers = nil
				if _, err := guestKube.CoreV1().Secrets("fx-guest-lab").Update(ctx, sec, metav1.UpdateOptions{}); err != nil && !apierrors.IsNotFound(err) {
					t.Logf("clear finalizers: %v", err)
				}
			}
			time.Sleep(100 * time.Millisecond)
			if _, err := engine.Reconcile(ctx, replica); err != nil {
				t.Fatal(err)
			}
			if err := host.Get(ctx, client.ObjectKeyFromObject(replica), replica); err != nil {
				t.Fatal(err)
			}
		}
		phase, reason, message = conditionReason(t, replica)
		if reader.calls != 1 {
			t.Fatalf("expected one recapture after refresh, got %d (phase=%s reason=%s)", reader.calls, phase, reason)
		}
		t.Logf("after refresh: phase=%s reason=%s message=%q plan=%#v", phase, reason, message, replica.Status.Plan)
		if replica.Status.Plan == nil || replica.Status.Plan.Omitted["not-selected"] < 1 {
			t.Fatalf("recaptured plan missing omitted count: phase=%s reason=%s message=%q plan=%#v", phase, reason, message, replica.Status.Plan)
		}
		_, err := guestKube.CoreV1().Secrets("fx-guest-lab").Get(ctx, "fx-chart-secret-unlisted", metav1.GetOptions{})
		if !apierrors.IsNotFound(err) {
			t.Fatalf("unlisted Secret was not pruned after refresh: phase=%s reason=%s err=%v", phase, reason, err)
		}
		if _, err := guestKube.CoreV1().Secrets("fx-guest-lab").Get(ctx, "fx-chart-secret-allowed-refresh", metav1.GetOptions{}); err != nil {
			t.Fatalf("granted Secret missing after refresh apply: %v", err)
		}
		t.Logf("refresh prune: phase=%s reason=%s message=%q captureCalls=%d", phase, reason, message, reader.calls)
		if phase != "Ready" {
			t.Fatalf("expected Ready after refresh, got phase=%s reason=%s message=%q", phase, reason, message)
		}
	})
}

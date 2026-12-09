package workflow

import (
	"context"
	"testing"
	"time"

	api "github.com/nimeshbuilds/cluster-replica/api/v1alpha1"
	"github.com/nimeshbuilds/cluster-replica/internal/catalog"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	sha0371 = "afb57fb5f2e3088519ffa9112fa0bfc3543bc3465f86f7e7e655ba30aea0d969"
	sha0378 = "c61e7d6c148a2a8aa405e48275dd60a302912c251273aa022621dcf2ef323a96"
)

func goldenReference(profile, version, sha string) api.RuntimeReference {
	return api.RuntimeReference{ReleaseName: catalog.Resolve("fx-owner-20").ReleaseName, Profile: profile, ChartVersion: version, ChartSHA256: sha, GuestKubernetesVersion: "v1.36.0"}
}

func TestWorkflowProvisionsEveryProfileWithItsOwnPin(t *testing.T) {
	for _, tc := range []struct{ profile, version, sha string }{
		{"vcluster-0.37.1-lab", "0.37.1", sha0371},
		{"vcluster-0.37.1-persistent", "0.37.1", sha0371},
		{"vcluster-0.37.8-lab", "0.37.8", sha0378},
		{"vcluster-0.37.8-persistent", "0.37.8", sha0378},
	} {
		t.Run(tc.profile, func(t *testing.T) {
			plan := storedPlan(planSecret("fx-source-dev", "fx-chart-secret-allowed", "fx-guest-lab", "Opaque", "helm"))
			engine, obj, rt, _, _ := reconcileFixtureProfile(t, plan, nil, tc.profile, nil)
			if _, err := engine.Reconcile(context.Background(), obj); err != nil {
				t.Fatal(err)
			}
			want := goldenReference(tc.profile, tc.version, tc.sha)
			if obj.Status.Runtime == nil || *obj.Status.Runtime != want {
				t.Fatalf("recorded %+v", obj.Status.Runtime)
			}
			if rt.ensure == 0 || rt.last.Reference != want {
				t.Fatalf("runtime not provisioned with the profile pin: ensure=%d ref=%+v", rt.ensure, rt.last.Reference)
			}
		})
	}
}

// A replica recorded by an operator that only knew 0.37.1 keeps provisioning
// against the 0.37.1 entry and is not reported as a profile mismatch.
func TestWorkflowExisting0371ReplicaIsNotBlocked(t *testing.T) {
	for _, profile := range []string{"vcluster-0.37.1-persistent", "vcluster-0.37.1-lab"} {
		t.Run(profile, func(t *testing.T) {
			recorded := goldenReference(profile, "0.37.1", sha0371)
			plan := storedPlan(planSecret("fx-source-dev", "fx-chart-secret-allowed", "fx-guest-lab", "Opaque", "helm"))
			engine, obj, rt, _, _ := reconcileFixtureProfile(t, plan, nil, profile, &recorded)
			if _, err := engine.Reconcile(context.Background(), obj); err != nil {
				t.Fatal(err)
			}
			if phase, reason, message := conditionReason(t, obj); phase == "Blocked" || reason == "ProfileMismatch" {
				t.Fatalf("existing 0.37.1 replica blocked: %s %s %q", phase, reason, message)
			}
			if *obj.Status.Runtime != recorded || rt.ensure == 0 || rt.last.Reference != recorded {
				t.Fatalf("recorded runtime changed or not ensured: %+v ensure=%d", obj.Status.Runtime, rt.ensure)
			}
		})
	}
}

func TestWorkflowRecordedPinMustMatchProfile(t *testing.T) {
	recorded := goldenReference("vcluster-0.37.8-persistent", "0.37.1", sha0371)
	plan := storedPlan(planSecret("fx-source-dev", "fx-chart-secret-allowed", "fx-guest-lab", "Opaque", "helm"))
	engine, obj, rt, _, _ := reconcileFixtureProfile(t, plan, nil, "vcluster-0.37.8-persistent", &recorded)
	if _, err := engine.Reconcile(context.Background(), obj); err != nil {
		t.Fatal(err)
	}
	if phase, reason, _ := conditionReason(t, obj); phase != "Blocked" || reason != "ProfileMismatch" {
		t.Fatalf("got %s %s", phase, reason)
	}
	if rt.ensure != 0 {
		t.Fatal("runtime ensured with a mismatched pin")
	}
}

func TestWorkflowCleanupForBothChartVersions(t *testing.T) {
	for _, tc := range []struct{ profile, version, sha string }{
		{"vcluster-0.37.1-persistent", "0.37.1", sha0371},
		{"vcluster-0.37.8-persistent", "0.37.8", sha0378},
	} {
		recorded := goldenReference(tc.profile, tc.version, tc.sha)
		plan := storedPlan(planSecret("fx-source-dev", "fx-chart-secret-allowed", "fx-guest-lab", "Opaque", "helm"))
		t.Run(tc.profile+"/ttl", func(t *testing.T) {
			engine, obj, rt, _, _ := reconcileFixtureProfile(t, plan, nil, tc.profile, &recorded)
			engine.Now = func() time.Time { return time.Date(2026, 11, 29, 14, 0, 0, 0, time.UTC) }
			if _, err := engine.Reconcile(context.Background(), obj); err != nil {
				t.Fatal(err)
			}
			if obj.Status.Phase != "Expired" || rt.deletes == 0 || rt.last.Reference != recorded || rt.ensure != 0 {
				t.Fatalf("ttl cleanup: phase=%s deletes=%d ensure=%d ref=%+v", obj.Status.Phase, rt.deletes, rt.ensure, rt.last.Reference)
			}
		})
		t.Run(tc.profile+"/delete", func(t *testing.T) {
			now := metav1.NewTime(time.Date(2026, 11, 29, 12, 10, 0, 0, time.UTC))
			engine, obj, rt, _, _ := reconcileFixtureProfile(t, plan, &now, tc.profile, &recorded)
			if _, err := engine.Reconcile(context.Background(), obj); err != nil {
				t.Fatal(err)
			}
			if obj.Status.Phase != "Cleaned" || rt.deletes == 0 || rt.last.Reference != recorded {
				t.Fatalf("delete cleanup: phase=%s deletes=%d", obj.Status.Phase, rt.deletes)
			}
		})
	}
}

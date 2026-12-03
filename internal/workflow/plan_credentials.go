package workflow

import (
	api "github.com/nimeshbuilds/cluster-replica/api/v1alpha1"
	"github.com/nimeshbuilds/cluster-replica/internal/planner"
	"github.com/nimeshbuilds/cluster-replica/internal/state"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// PlanCredentialsAllowed re-checks every stored v1 Secret against the current
// grant using only plan fields. It does not read the cluster. Callers that
// invoke apply() directly (including stored-plan replay) must call this
// before any guest write so a denied plan produces zero Create or Update
// calls. Reconcile does so before approval, runtime, and the apply loop.
func PlanCredentialsAllowed(plan *state.Plan, grant *api.ReplicaGrant, spec *api.ReplicationSpec) error {
	return planCredentialsAllowed(plan, grant, spec)
}

func planCredentialsAllowed(plan *state.Plan, grant *api.ReplicaGrant, spec *api.ReplicationSpec) error {
	if plan == nil {
		return nil
	}
	for _, o := range plan.Objects {
		if o.APIVersion != "v1" || o.Kind != "Secret" {
			continue
		}
		obj := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "v1",
			"kind":       "Secret",
			"metadata":   map[string]any{"namespace": o.SourceNamespace, "name": o.SourceName},
		}}
		if typ, _ := o.Desired["type"].(string); typ != "" {
			obj.Object["type"] = typ
		}
		if !planner.CredentialAllowed(obj, grant, spec) {
			return failure("PlanCredentialNotAllowed", "The stored plan contains a Secret this grant no longer allows; request a refresh.")
		}
	}
	return nil
}

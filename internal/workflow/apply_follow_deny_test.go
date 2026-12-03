package workflow

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

func TestFollowDeniesDisallowedSourceSecret(t *testing.T) {
	// A granted-name source Secret recreated as kubernetes.io/service-account-token
	// must be denied on the Follow path. The initial Snapshot apply may already
	// have written the stored Opaque object (and a Namespace), so applyCalls may
	// be greater than zero; the guest must not become a service-account-token
	// Secret and must not receive the denied-type payload.
	//
	// The fake dynamic client used by attachReadyRuntime does not assign UIDs
	// on a follow-transform update the way a real apiserver would; this test
	// therefore asserts denial reason, guest type, and payload, not UID
	// assignment on the follow write.
	o := planSecret("fx-source-dev", "fx-chart-secret-allowed", "fx-guest-lab", "Opaque", "helm")
	o.SourceUID = "fx-src-uid-1"
	engine, obj, rt, _, host := reconcileFixture(t, storedPlan(o))
	obj.Spec.Replication.Secrets = "Follow"
	if err := host.Update(context.Background(), obj); err != nil {
		t.Fatal(err)
	}
	source := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:   "fx-source-dev",
			Name:        "fx-chart-secret-allowed",
			Annotations: map[string]string{"kubernetes.io/service-account.name": "fx-sa"},
		},
		Type: corev1.SecretTypeServiceAccountToken,
		Data: map[string][]byte{"token": []byte("synthetic-denied-type")},
	}
	if err := host.Create(context.Background(), source); err != nil {
		t.Fatal(err)
	}
	attachReadyRuntime(t, engine, host, rt)
	var calls int
	engine.applyCalls = &calls
	if _, err := engine.Reconcile(context.Background(), obj); err != nil {
		t.Fatal(err)
	}
	phase, reason, message := conditionReason(t, obj)
	conn, err := engine.connect(context.Background(), nil, "")
	if err != nil {
		t.Fatalf("inspect guest: %v", err)
	}
	guest, getErr := conn.Dynamic.Resource(schema.GroupVersionResource{Version: "v1", Resource: "secrets"}).Namespace("fx-guest-lab").Get(context.Background(), "fx-chart-secret-allowed", metav1.GetOptions{})
	gtype := ""
	var payload []byte
	if getErr == nil {
		gtype, _ = guest.Object["type"].(string)
		if data, ok := guest.Object["data"].(map[string]any); ok {
			if tok, ok := data["token"]; ok {
				payload, _ = tok.([]byte)
				if payload == nil {
					if s, ok := tok.(string); ok {
						payload = []byte(s)
					}
				}
			}
		}
	}
	t.Logf("follow deny: specMode=%s phase=%s reason=%s applyCalls=%d guestType=%q msg=%q", obj.Spec.Replication.Secrets, phase, reason, calls, gtype, message)
	if reason != "SecretFollowDenied" {
		t.Fatalf("follow did not deny a disallowed source: phase=%s reason=%s message=%q applyCalls=%d", phase, reason, message, calls)
	}
	if gtype == string(corev1.SecretTypeServiceAccountToken) {
		t.Fatalf("denied-type source reached the guest as type %q", gtype)
	}
	if string(payload) == "synthetic-denied-type" {
		t.Fatal("denied-type source data reached the guest")
	}
}

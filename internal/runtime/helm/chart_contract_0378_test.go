package helm

import (
	"context"
	"io"
	"log/slog"
	"os"
	"strings"
	"testing"

	"github.com/nimeshbuilds/cluster-replica/internal/catalog"
	"helm.sh/helm/v4/pkg/action"
	"helm.sh/helm/v4/pkg/chart"
	"helm.sh/helm/v4/pkg/chart/common"
	"helm.sh/helm/v4/pkg/kube"
	"helm.sh/helm/v4/pkg/release"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// Real upstream 0.37.8 chart schema/render checks, not live-cluster tests.
func load0378(t *testing.T) chart.Charter {
	t.Helper()
	path := os.Getenv("VCLUSTER_CHART_0378")
	if path == "" {
		t.Skip("set VCLUSTER_CHART_0378 to run the 0.37.8 contract check (make test-contract)")
	}
	ch, err := LoadChart(context.Background(), pinned(t, catalog.Profile0378), path)
	if err != nil {
		t.Fatal(err)
	}
	return ch
}

func render0378(t *testing.T, ch chart.Charter, version, profile string) release.Accessor {
	t.Helper()
	cfg := action.NewConfiguration(action.ConfigurationSetLogger(slog.NewTextHandler(io.Discard, nil)))
	install := action.NewInstall(cfg)
	install.DryRunStrategy = action.DryRunClient
	install.ReleaseName = "contract-test"
	install.Namespace = "lab"
	install.WaitStrategy = kube.HookOnlyStrategy
	var err error
	install.KubeVersion, err = common.ParseKubeVersion(version)
	if err != nil {
		t.Fatal(err)
	}
	rel, err := install.RunWithContext(context.Background(), ch, catalog.ValuesProfile("contract-uid", profile))
	if err != nil {
		t.Fatal(err)
	}
	a, err := release.NewAccessor(rel)
	if err != nil {
		t.Fatal(err)
	}
	if len(a.Hooks()) != 0 {
		t.Fatal("profile requires hooks, which this adapter disables")
	}
	if !strings.Contains(a.Manifest(), "ghcr.io/loft-sh/vcluster-oss:0.37.8") {
		t.Fatal("OSS runtime image not pinned to 0.37.8")
	}
	if strings.Contains(a.Manifest(), "ghcr.io/loft-sh/vcluster-oss:0.37.1") {
		t.Fatal("0.37.8 profile rendered the 0.37.1 image")
	}
	if !strings.Contains(a.Manifest(), "ghcr.io/loft-sh/kubernetes:v1.36.0") {
		t.Fatal("guest version drifted")
	}
	return a
}

func TestPinnedChartContract0378Lab(t *testing.T) {
	ch := load0378(t)
	for _, version := range []string{"v1.35.0", "v1.36.0", "v1.37.0"} {
		t.Run(version, func(t *testing.T) {
			a := render0378(t, ch, version, catalog.Profile0378)
			objects, err := manifestObjects(a.Manifest(), "lab")
			if err != nil {
				t.Fatalf("profile exceeds cleanup/RBAC scope: %v", err)
			}
			deployments := 0
			for _, obj := range objects {
				if obj.GetAnnotations()["helm.sh/resource-policy"] == "keep" {
					t.Fatal("profile retains chart objects")
				}
				switch obj.GetKind() {
				case "StatefulSet":
					t.Fatal("lab profile rendered a StatefulSet")
				case "Deployment":
					deployments++
					if obj.GetLabels()[catalog.OwnerLabel] != "contract-uid" {
						t.Fatal("ownership label not rendered")
					}
					if _, ok := obj.Object["spec"].(map[string]any)["volumeClaimTemplates"]; ok {
						t.Fatal("lab control plane unexpectedly requests persistent storage")
					}
					// 0.37.8 replaces the lab control-plane pod instead of surging a second one.
					strategy, _, _ := unstructured.NestedString(obj.Object, "spec", "strategy", "type")
					if strategy != "Recreate" {
						t.Fatalf("lab Deployment strategy %q, want Recreate", strategy)
					}
				}
			}
			if deployments != 1 {
				t.Fatalf("want one control-plane Deployment, got %d", deployments)
			}
		})
	}
}

func TestPinnedChartContract0378Persistent(t *testing.T) {
	ch := load0378(t)
	for _, version := range []string{"v1.35.0", "v1.36.0", "v1.37.0"} {
		t.Run(version, func(t *testing.T) {
			a := render0378(t, ch, version, catalog.PersistentProfile0378)
			objects, err := manifestObjects(a.Manifest(), "lab")
			if err != nil {
				t.Fatal(err)
			}
			found := 0
			for _, obj := range objects {
				if obj.GetAnnotations()["helm.sh/resource-policy"] == "keep" {
					t.Fatal("profile retains chart objects")
				}
				if obj.GetKind() == "Deployment" {
					t.Fatal("persistent profile rendered a Deployment")
				}
				if obj.GetKind() != "StatefulSet" {
					continue
				}
				found++
				if obj.GetLabels()[catalog.OwnerLabel] != "contract-uid" {
					t.Fatal("ownership label not rendered")
				}
				policy, _, _ := unstructured.NestedString(obj.Object, "spec", "persistentVolumeClaimRetentionPolicy", "whenDeleted")
				if policy != "Delete" {
					t.Fatal("control-plane PVC is retained")
				}
				claims, _, _ := unstructured.NestedSlice(obj.Object, "spec", "volumeClaimTemplates")
				if len(claims) != 1 {
					t.Fatal("durable profile must have one control-plane PVC")
				}
			}
			if found != 1 {
				t.Fatalf("want one control-plane StatefulSet, got %d", found)
			}
		})
	}
}

// The installer must already hold every permission in the 0.37.8 upstream Role.
func TestPinnedChartContract0378RBAC(t *testing.T) {
	checkRBACContract(t, load0378(t), []string{catalog.Profile0378, catalog.PersistentProfile0378})
}

// Both real archives supplied together: each profile loads its own chart, and
// a profile without a matching archive fails instead of downloading.
func TestPinnedChartContractArchivesSelectedByProfile(t *testing.T) {
	old, current := os.Getenv("VCLUSTER_CHART"), os.Getenv("VCLUSTER_CHART_0378")
	if old == "" || current == "" {
		t.Skip("set VCLUSTER_CHART and VCLUSTER_CHART_0378 (make test-contract)")
	}
	for profile, want := range map[string]string{catalog.Profile: "0.37.1", catalog.PersistentProfile: "0.37.1", catalog.Profile0378: "0.37.8", catalog.PersistentProfile0378: "0.37.8"} {
		for _, paths := range [][]string{{old, current}, {current, old}} {
			ch, err := LoadChart(context.Background(), pinned(t, profile), paths...)
			if err != nil {
				t.Fatalf("%s: %v", profile, err)
			}
			accessor, err := chart.NewAccessor(ch)
			if err != nil || accessor.MetadataAsMap()["Version"] != want {
				t.Fatalf("%s loaded chart %v", profile, accessor.MetadataAsMap()["Version"])
			}
		}
	}
	// A single 0.37.1 archive, as an existing --chart-path setup supplies it.
	if _, err := LoadChart(context.Background(), pinned(t, catalog.Profile), old); err != nil {
		t.Fatalf("single 0.37.1 archive no longer loads: %v", err)
	}
	if _, err := LoadChart(context.Background(), pinned(t, catalog.Profile0378), old); err == nil || !strings.Contains(err.Error(), "SHA-256 mismatch") {
		t.Fatalf("0.37.8 profile accepted the 0.37.1 archive: %v", err)
	}
}

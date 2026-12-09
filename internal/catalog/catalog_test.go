package catalog

import (
	v1alpha1 "github.com/nimeshbuilds/cluster-replica/api/v1alpha1"
	"testing"
)

func TestValidateLifetimeAndExplicitCleanupContract(t *testing.T) {
	for _, ttl := range []string{"5m", "1h", "168h", "9999m"} {
		if _, err := Validate(v1alpha1.ClusterReplicaSpec{Profile: Profile, TTL: ttl, CleanupPolicy: "HelmReleaseOnly"}); err != nil {
			t.Errorf("valid %s: %v", ttl, err)
		}
	}
	for _, ttl := range []string{"", "4m", "169h", "-1h", "1h30m", "0h", "1.5h", "99999m"} {
		if _, err := Validate(v1alpha1.ClusterReplicaSpec{Profile: Profile, TTL: ttl, CleanupPolicy: "HelmReleaseOnly"}); err == nil {
			t.Errorf("accepted invalid lifetime %q", ttl)
		}
	}
	for _, spec := range []v1alpha1.ClusterReplicaSpec{
		{Profile: "latest", TTL: "1h", CleanupPolicy: "HelmReleaseOnly"},
		{Profile: Profile, TTL: "1h", CleanupPolicy: "DeleteEverything"},
	} {
		if _, err := Validate(spec); err == nil {
			t.Fatal("accepted unsupported contract")
		}
	}
}

func TestReleaseIdentitySurvivesRestartsButNotUIDReuse(t *testing.T) {
	a, b := Resolve("uid-first"), Resolve("uid-second")
	if a != Resolve("uid-first") {
		t.Fatal("unstable identity")
	}
	if a.ReleaseName == b.ReleaseName {
		t.Fatal("UID reuse collided")
	}
	if len(a.ReleaseName) > 53 {
		t.Fatal("invalid Helm name length")
	}
}

func TestCatalogPinsEveryProfileExactly(t *testing.T) {
	want := map[string]struct {
		persistent   bool
		version, sha string
		url          string
	}{
		"vcluster-0.37.1-lab":        {false, "0.37.1", "afb57fb5f2e3088519ffa9112fa0bfc3543bc3465f86f7e7e655ba30aea0d969", "https://charts.loft.sh/charts/vcluster-0.37.1.tgz"},
		"vcluster-0.37.1-persistent": {true, "0.37.1", "afb57fb5f2e3088519ffa9112fa0bfc3543bc3465f86f7e7e655ba30aea0d969", "https://charts.loft.sh/charts/vcluster-0.37.1.tgz"},
		"vcluster-0.37.8-lab":        {false, "0.37.8", "c61e7d6c148a2a8aa405e48275dd60a302912c251273aa022621dcf2ef323a96", "https://charts.loft.sh/charts/vcluster-0.37.8.tgz"},
		"vcluster-0.37.8-persistent": {true, "0.37.8", "c61e7d6c148a2a8aa405e48275dd60a302912c251273aa022621dcf2ef323a96", "https://charts.loft.sh/charts/vcluster-0.37.8.tgz"},
	}
	profiles := Profiles()
	if len(profiles) != len(want) {
		t.Fatalf("profiles = %v", profiles)
	}
	for _, profile := range profiles {
		w, ok := want[profile]
		e, found := Lookup(profile)
		if !ok || !found || e.Persistent != w.persistent || e.ChartVersion != w.version || e.ChartSHA256 != w.sha || e.ChartURL != w.url || e.GuestVersion != "v1.36.0" {
			t.Fatalf("unexpected entry for %s: %+v", profile, e)
		}
		if IsPersistent(profile) != w.persistent {
			t.Fatalf("IsPersistent(%s)", profile)
		}
		if _, err := Validate(v1alpha1.ClusterReplicaSpec{Profile: profile, TTL: "1h", CleanupPolicy: "HelmReleaseOnly"}); err != nil {
			t.Fatalf("valid profile %s rejected: %v", profile, err)
		}
		ref := ResolveProfile("uid", profile)
		if ref.Profile != profile || ref.ChartVersion != w.version || ref.ChartSHA256 != w.sha || ref.GuestKubernetesVersion != "v1.36.0" || ref.ReleaseName != Resolve("uid").ReleaseName {
			t.Fatalf("unexpected reference for %s: %+v", profile, ref)
		}
	}
	if _, ok := Lookup("vcluster-0.37.9-lab"); ok || IsPersistent("latest") {
		t.Fatal("unknown profile resolved")
	}
	if ref := ResolveProfile("uid", "latest"); ref.ChartVersion != "" || ref.ChartSHA256 != "" {
		t.Fatal("unknown profile received a chart pin")
	}
}

// The 0.37.1 defaults must not move when newer entries are added.
func TestDefaultProfilesStayOn0371(t *testing.T) {
	if Profile != "vcluster-0.37.1-lab" || PersistentProfile != "vcluster-0.37.1-persistent" || ChartVersion != "0.37.1" || ChartSHA256 != "afb57fb5f2e3088519ffa9112fa0bfc3543bc3465f86f7e7e655ba30aea0d969" {
		t.Fatal("default profile pin changed")
	}
	if Resolve("uid") != ResolveProfile("uid", Profile) {
		t.Fatal("Resolve no longer uses the default lab profile")
	}
}

func TestValuesFollowTheProfileEntry(t *testing.T) {
	for profile, tag := range map[string]string{Profile: "0.37.1", PersistentProfile: "0.37.1", Profile0378: "0.37.8", PersistentProfile0378: "0.37.8"} {
		values := ValuesProfile("uid", profile)
		set := values["controlPlane"].(map[string]any)["statefulSet"].(map[string]any)
		if got := set["image"].(map[string]any)["tag"]; got != tag {
			t.Fatalf("%s image tag %v", profile, got)
		}
		enabled := set["persistence"].(map[string]any)["volumeClaim"].(map[string]any)["enabled"]
		if enabled != IsPersistent(profile) {
			t.Fatalf("%s persistence %v", profile, enabled)
		}
		guest := values["controlPlane"].(map[string]any)["distro"].(map[string]any)["k8s"].(map[string]any)["image"].(map[string]any)["tag"]
		if guest != "v1.36.0" {
			t.Fatalf("%s guest %v", profile, guest)
		}
	}
}

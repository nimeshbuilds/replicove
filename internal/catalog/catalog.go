// Package catalog owns exact upstream versions and their values translation.
package catalog

import (
	"crypto/sha256"
	"fmt"
	"regexp"
	"time"

	v1alpha1 "github.com/nimeshbuilds/cluster-replica/api/v1alpha1"
)

const (
	// Profile, PersistentProfile and the unsuffixed pins remain the 0.37.1
	// defaults. Recorded runtimes keep resolving to the entry they were created with.
	Profile           = "vcluster-0.37.1-lab"
	PersistentProfile = "vcluster-0.37.1-persistent"
	ChartVersion      = "0.37.1"
	ChartURL          = "https://charts.loft.sh/charts/vcluster-0.37.1.tgz"
	ChartSHA256       = "afb57fb5f2e3088519ffa9112fa0bfc3543bc3465f86f7e7e655ba30aea0d969"
	GuestVersion      = "v1.36.0"
	OwnerLabel        = "replica.nimeshbuilds.dev/uid"

	Profile0378           = "vcluster-0.37.8-lab"
	PersistentProfile0378 = "vcluster-0.37.8-persistent"
	ChartVersion0378      = "0.37.8"
	ChartURL0378          = "https://charts.loft.sh/charts/vcluster-0.37.8.tgz"
	ChartSHA256_0378      = "c61e7d6c148a2a8aa405e48275dd60a302912c251273aa022621dcf2ef323a96"
)

// Entry pins one runtime profile to an exact chart archive and guest version.
type Entry struct {
	Profile      string
	Persistent   bool
	ChartVersion string
	ChartURL     string
	ChartSHA256  string
	GuestVersion string
}

var entries = []Entry{
	{Profile: Profile, ChartVersion: ChartVersion, ChartURL: ChartURL, ChartSHA256: ChartSHA256, GuestVersion: GuestVersion},
	{Profile: PersistentProfile, Persistent: true, ChartVersion: ChartVersion, ChartURL: ChartURL, ChartSHA256: ChartSHA256, GuestVersion: GuestVersion},
	{Profile: Profile0378, ChartVersion: ChartVersion0378, ChartURL: ChartURL0378, ChartSHA256: ChartSHA256_0378, GuestVersion: GuestVersion},
	{Profile: PersistentProfile0378, Persistent: true, ChartVersion: ChartVersion0378, ChartURL: ChartURL0378, ChartSHA256: ChartSHA256_0378, GuestVersion: GuestVersion},
}

// Lookup returns the exact pin for a supported profile.
func Lookup(profile string) (Entry, bool) {
	for _, e := range entries {
		if e.Profile == profile {
			return e, true
		}
	}
	return Entry{}, false
}

// Profiles lists every supported profile in catalog order.
func Profiles() []string {
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		out = append(out, e.Profile)
	}
	return out
}

// IsPersistent reports whether a supported profile uses a persistent control plane.
func IsPersistent(profile string) bool {
	e, ok := Lookup(profile)
	return ok && e.Persistent
}

var ttlPattern = regexp.MustCompile(`^([1-9][0-9]{0,3}m|[1-9][0-9]{0,2}h)$`)

func Validate(spec v1alpha1.ClusterReplicaSpec) (time.Duration, error) {
	if _, ok := Lookup(spec.Profile); !ok {
		return 0, fmt.Errorf("unknown profile: use %s", Profile)
	}
	if spec.CleanupPolicy != "HelmReleaseOnly" {
		return 0, fmt.Errorf("cleanupPolicy must acknowledge HelmReleaseOnly")
	}
	ttl, err := time.ParseDuration(spec.TTL)
	if err != nil || !ttlPattern.MatchString(spec.TTL) || ttl < 5*time.Minute || ttl > 168*time.Hour {
		return 0, fmt.Errorf("ttl must be a whole number of minutes or hours between 5m and 168h")
	}
	return ttl, nil
}

// The name is derived from the immutable Kubernetes UID, never from a reusable CR name.
func Resolve(uid string) v1alpha1.RuntimeReference { return ResolveProfile(uid, Profile) }

// ResolveProfile pins the reference to the profile's own catalog entry. An
// unknown profile gets no chart pin, so comparisons against it fail closed.
func ResolveProfile(uid, profile string) v1alpha1.RuntimeReference {
	hash := sha256.Sum256([]byte(uid))
	e, _ := Lookup(profile)
	return v1alpha1.RuntimeReference{
		ReleaseName: fmt.Sprintf("cr-%x", hash[:12]), Profile: profile,
		ChartVersion: e.ChartVersion, ChartSHA256: e.ChartSHA256,
		GuestKubernetesVersion: e.GuestVersion,
	}
}

// Values is the only chart-specific translation surface. The lab control plane
// deliberately uses emptyDir and has no host-wide discovery permissions.
func Values(uid string) map[string]any { return ValuesProfile(uid, Profile) }

func ValuesProfile(uid, profile string) map[string]any {
	e, _ := Lookup(profile)
	// Local names keep the values literals identical to the single-pin form,
	// which hack/check-vcluster-update.py mirrors and checks for drift.
	persistent, ChartVersion, GuestVersion := e.Persistent, e.ChartVersion, e.GuestVersion
	return map[string]any{
		"rbac": map[string]any{
			"clusterRole":               map[string]any{"enabled": false},
			"enableVolumeSnapshotRules": map[string]any{"enabled": false},
		},
		"controlPlane": map[string]any{
			"distro": map[string]any{"k8s": map[string]any{"enabled": true, "image": map[string]any{"tag": GuestVersion}}},
			"statefulSet": map[string]any{
				"image":       map[string]any{"repository": "loft-sh/vcluster-oss", "tag": ChartVersion},
				"labels":      map[string]any{OwnerLabel: uid},
				"pods":        map[string]any{"labels": map[string]any{OwnerLabel: uid}},
				"persistence": map[string]any{"volumeClaim": map[string]any{"enabled": persistent, "retentionPolicy": "Delete", "size": "1Gi"}},
			},
		},
	}
}

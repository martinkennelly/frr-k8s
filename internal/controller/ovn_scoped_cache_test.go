// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base32"
	"fmt"
	"math/rand"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/prometheus/client_golang/prometheus/testutil"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	frrk8sv1beta1 "github.com/metallb/frr-k8s/api/v1beta1"
	"github.com/metallb/frr-k8s/internal/logging"
)

const (
	testNode       = "worker-0"
	testHostname   = "worker-0.example.org"
	testOtherNode  = "worker-1"
	testOtherHost  = "worker-1.example.org"
	testLabelKey   = OVNRouteAdvertisementsNodeLabel
	testLabelValue = testNode
)

func testNodeLabels() map[string]string {
	return map[string]string{
		kubernetesHostnameLabel:          testHostname,
		"node-role.kubernetes.io/worker": "",
	}
}

func otherNodeLabels() map[string]string {
	return map[string]string{
		kubernetesHostnameLabel:          testOtherHost,
		"node-role.kubernetes.io/worker": "",
	}
}

func testConfig(name, namespace, nodeLabel string, selector metav1.LabelSelector) frrk8sv1beta1.FRRConfiguration {
	cfg := frrk8sv1beta1.FRRConfiguration{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			UID:       types.UID(name + "-uid"),
		},
		Spec: frrk8sv1beta1.FRRConfigurationSpec{NodeSelector: selector},
	}
	if nodeLabel != "" {
		cfg.Labels = map[string]string{testLabelKey: nodeLabel}
	}
	return cfg
}

func hostnameSelector(hostname string) metav1.LabelSelector {
	return metav1.LabelSelector{MatchLabels: map[string]string{kubernetesHostnameLabel: hostname}}
}

func unlabeledSelector() metav1.LabelSelector {
	return metav1.LabelSelector{}
}

func roleSelector() metav1.LabelSelector {
	return metav1.LabelSelector{MatchLabels: map[string]string{"node-role.kubernetes.io/worker": ""}}
}

func TestRouteAdvertisementsNodeLabel(t *testing.T) {
	names := []string{
		"worker.example.org",
		strings.Repeat("a", validation.LabelValueMaxLength),
		strings.Repeat("a", validation.LabelValueMaxLength) + ".example.org",
		strings.Repeat(strings.Repeat("a", validation.LabelValueMaxLength)+".", 3) + strings.Repeat("b", 61),
	}
	for _, name := range names {
		t.Run(name, func(t *testing.T) {
			value := RouteAdvertisementsNodeLabel(name)
			if errs := validation.IsValidLabelValue(value); len(errs) != 0 {
				t.Fatalf("invalid label value %q: %v", value, errs)
			}
			if value != RouteAdvertisementsNodeLabel(name) {
				t.Fatal("label is not deterministic")
			}
			if len(name) <= validation.LabelValueMaxLength {
				if value != name {
					t.Fatalf("short name changed: got %q", value)
				}
				return
			}
			digest := sha256.Sum256([]byte(name))
			want := "node_" + base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(digest[:])
			if value != want {
				t.Fatalf("long name hash mismatch: got %q want %q", value, want)
			}
			other := name[:len(name)-1] + "c"
			if value == RouteAdvertisementsNodeLabel(other) {
				t.Fatal("different long names produced the same label")
			}
		})
	}
}

func TestNodeLabelSelectors(t *testing.T) {
	primary := PrimaryNodeLabelSelector(testLabelKey, testLabelValue)
	fallback := FallbackNodeLabelSelector(testLabelKey)

	labeled := labels.Set{testLabelKey: testLabelValue}
	other := labels.Set{testLabelKey: testOtherNode}
	unlabeled := labels.Set{"app": "test"}

	if !primary.Matches(labeled) {
		t.Fatal("primary selector must match the local node label")
	}
	if primary.Matches(other) || primary.Matches(unlabeled) {
		t.Fatal("primary selector must not match other-node or unlabeled configs")
	}
	if !fallback.Matches(unlabeled) {
		t.Fatal("fallback selector must match unlabeled configs")
	}
	if fallback.Matches(labeled) || fallback.Matches(other) {
		t.Fatal("fallback selector must not match any labeled config")
	}
}

func TestMergeFRRConfigurationsLifecycle(t *testing.T) {
	localLabeled := testConfig("local", "ns", testLabelValue, hostnameSelector(testHostname))
	unlabeled := testConfig("unlabeled", "ns", "", unlabeledSelector())
	multiNode := testConfig("multi", "ns", "", roleSelector())

	t.Run("unlabeled and local labeled configs are unioned", func(t *testing.T) {
		merged, err := mergeFRRConfigurations(
			[]frrk8sv1beta1.FRRConfiguration{localLabeled},
			[]frrk8sv1beta1.FRRConfiguration{unlabeled, multiNode},
			testNodeLabels(), testLabelKey, testLabelValue, nil)
		if err != nil {
			t.Fatal(err)
		}
		if len(merged) != 3 {
			t.Fatalf("got %d configs, want 3", len(merged))
		}
	})

	t.Run("labeled multi-node config is rejected", func(t *testing.T) {
		invalid := testConfig("labeled-multi", "ns", testLabelValue, roleSelector())
		_, err := mergeFRRConfigurations(
			[]frrk8sv1beta1.FRRConfiguration{invalid}, nil,
			testNodeLabels(), testLabelKey, testLabelValue, nil)
		if err == nil || !strings.Contains(err.Error(), "does not pin") {
			t.Fatalf("expected label authority error, got %v", err)
		}
	})

	t.Run("labeled matchExpressions config is rejected", func(t *testing.T) {
		invalid := testConfig("labeled-expr", "ns", testLabelValue, metav1.LabelSelector{
			MatchLabels: map[string]string{kubernetesHostnameLabel: testHostname},
			MatchExpressions: []metav1.LabelSelectorRequirement{{
				Key:      "node-role.kubernetes.io/worker",
				Operator: metav1.LabelSelectorOpExists,
			}},
		})
		_, err := mergeFRRConfigurations(
			[]frrk8sv1beta1.FRRConfiguration{invalid}, nil,
			testNodeLabels(), testLabelKey, testLabelValue, nil)
		if err == nil || !strings.Contains(err.Error(), "matchExpressions") {
			t.Fatalf("expected matchExpressions error, got %v", err)
		}
	})

	t.Run("labeled config pinned to another hostname is skipped", func(t *testing.T) {
		stale := testConfig("wrong-host", "ns", testLabelValue, hostnameSelector(testOtherHost))
		merged, err := mergeFRRConfigurations(
			[]frrk8sv1beta1.FRRConfiguration{stale}, nil,
			testNodeLabels(), testLabelKey, testLabelValue, nil)
		if err != nil {
			t.Fatalf("stale labeled config must be skipped, got %v", err)
		}
		if len(merged) != 0 {
			t.Fatalf("stale labeled config was not skipped: %v", merged)
		}
	})

	t.Run("recreated config prefers the newer UID", func(t *testing.T) {
		oldCfg := testConfig("recreated", "ns", testLabelValue, hostnameSelector(testHostname))
		oldCfg.UID = "old"
		oldCfg.CreationTimestamp = metav1.NewTime(time.Now().Add(-time.Hour))
		newCfg := oldCfg.DeepCopy()
		newCfg.UID = "new"
		newCfg.CreationTimestamp = metav1.NewTime(time.Now())
		merged, err := mergeFRRConfigurations(
			[]frrk8sv1beta1.FRRConfiguration{oldCfg},
			[]frrk8sv1beta1.FRRConfiguration{*newCfg},
			testNodeLabels(), testLabelKey, testLabelValue, nil)
		if err != nil {
			t.Fatal(err)
		}
		if len(merged) != 1 || merged[0].UID != "new" {
			t.Fatalf("expected newer UID, got %v", merged)
		}
	})

	t.Run("shuffled union is deterministic", func(t *testing.T) {
		primary := []frrk8sv1beta1.FRRConfiguration{localLabeled}
		fallback := []frrk8sv1beta1.FRRConfiguration{unlabeled, multiNode}
		want, err := mergeFRRConfigurations(primary, fallback, testNodeLabels(), testLabelKey, testLabelValue, nil)
		if err != nil {
			t.Fatal(err)
		}
		rng := rand.New(rand.NewSource(42))
		for i := 0; i < 50; i++ {
			rng.Shuffle(len(primary), func(i, j int) { primary[i], primary[j] = primary[j], primary[i] })
			rng.Shuffle(len(fallback), func(i, j int) { fallback[i], fallback[j] = fallback[j], fallback[i] })
			got, err := mergeFRRConfigurations(primary, fallback, testNodeLabels(), testLabelKey, testLabelValue, nil)
			if err != nil {
				t.Fatal(err)
			}
			if diff := cmp.Diff(want, got); diff != "" {
				t.Fatalf("shuffled union differs (-want +got):\n%s", diff)
			}
		}
	})
}

// TestTwoCacheUnionMatchesFullList is the offline per-VRF config equivalence
// gate: for every lifecycle transition, the configsForNode result from the
// two-cache union must equal the result from the legacy namespace-wide list,
// including other nodes' labeled configs. With unique hostnames those
// other-node selectors do not match the local node, so the two selections
// must be identical.
func TestTwoCacheUnionMatchesFullList(t *testing.T) {
	const cudnCount = 100
	local := make([]frrk8sv1beta1.FRRConfiguration, 0, cudnCount)
	unlabeled := []frrk8sv1beta1.FRRConfiguration{
		testConfig("template", "ns", "", unlabeledSelector()),
		testConfig("receive", "ns", "", unlabeledSelector()),
	}
	for i := 0; i < cudnCount; i++ {
		local = append(local, testConfig(fmt.Sprintf("cudn-%d-local", i), "ns", testLabelValue, hostnameSelector(testHostname)))
	}
	// Other nodes' per-node configs are present in the legacy
	// namespace-wide list but unreachable through either cache selector.
	// With unique hostnames their selectors do not match this node, so the
	// full-list and two-cache selections must be identical.
	otherNode := make([]frrk8sv1beta1.FRRConfiguration, 0, cudnCount)
	for i := 0; i < cudnCount; i++ {
		otherNode = append(otherNode, testConfig(fmt.Sprintf("cudn-%d-other", i), "ns", testOtherNode, hostnameSelector(testOtherHost)))
	}

	nodeLabels := testNodeLabels()
	compare := func(primary, fallback []frrk8sv1beta1.FRRConfiguration) {
		t.Helper()
		// The baseline is the legacy namespace-wide list, including other
		// nodes' labeled configs.
		full := append([]frrk8sv1beta1.FRRConfiguration{}, primary...)
		full = append(full, fallback...)
		full = append(full, otherNode...)
		want, err := configsForNode(full, nodeLabels)
		if err != nil {
			t.Fatal(err)
		}
		merged, err := mergeFRRConfigurations(primary, fallback, nodeLabels, testLabelKey, testLabelValue, nil)
		if err != nil {
			t.Fatal(err)
		}
		got, err := configsForNode(merged, nodeLabels)
		if err != nil {
			t.Fatal(err)
		}
		sort.Slice(want, func(i, j int) bool { return want[i].Name < want[j].Name })
		sort.Slice(got, func(i, j int) bool { return got[i].Name < got[j].Name })
		if diff := cmp.Diff(want, got); diff != "" {
			t.Fatalf("two-cache selection differs from full list (-want +got):\n%s", diff)
		}
	}

	primary := append([]frrk8sv1beta1.FRRConfiguration{}, local...)
	fallback := append([]frrk8sv1beta1.FRRConfiguration{}, unlabeled...)
	compare(primary, fallback)

	// OVN label backfill: an unlabeled config becomes local-labeled.
	backfilled := testConfig("backfilled", "ns", "", unlabeledSelector())
	fallback = append(fallback, backfilled)
	compare(primary, fallback)
	backfilled.Labels = map[string]string{testLabelKey: testLabelValue}
	backfilled.Spec.NodeSelector = hostnameSelector(testHostname)
	fallback = fallback[:len(fallback)-1]
	primary = append(primary, backfilled)
	compare(primary, fallback)

	// Label removal: the config returns to the fallback cache.
	removed := primary[len(primary)-1]
	primary = primary[:len(primary)-1]
	removed.Labels = nil
	removed.Spec.NodeSelector = unlabeledSelector()
	fallback = append(fallback, removed)
	compare(primary, fallback)

	// Update of a local config in the primary cache.
	primary[0].Spec.BGP.Routers = []frrk8sv1beta1.Router{{ASN: 64512, Prefixes: []string{"192.0.2.0/24"}}}
	compare(primary, fallback)

	// Deletion of a local config.
	primary = primary[1:]
	compare(primary, fallback)

	// Update of an unlabeled config in the fallback cache.
	fallback[0].Spec.BGP.Routers = []frrk8sv1beta1.Router{{ASN: 64512, Prefixes: []string{"198.51.100.0/24"}}}
	compare(primary, fallback)
}

func TestMergeExcludesOtherNodeLabeledConfigs(t *testing.T) {
	// The cache selectors make another node's labeled config unreachable in
	// normal operation. The merge still fails safe if a stale or
	// misconfigured cache surfaces one.
	other := testConfig("other", "ns", testOtherNode, hostnameSelector(testOtherHost))
	for _, tc := range []struct {
		name     string
		primary  []frrk8sv1beta1.FRRConfiguration
		fallback []frrk8sv1beta1.FRRConfiguration
	}{
		{name: "primary", primary: []frrk8sv1beta1.FRRConfiguration{other}},
		{name: "fallback", fallback: []frrk8sv1beta1.FRRConfiguration{other}},
		{name: "both", primary: []frrk8sv1beta1.FRRConfiguration{other}, fallback: []frrk8sv1beta1.FRRConfiguration{other}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			merged, err := mergeFRRConfigurations(tc.primary, tc.fallback, testNodeLabels(), testLabelKey, testLabelValue, nil)
			if err != nil {
				t.Fatal(err)
			}
			if len(merged) != 0 {
				t.Fatalf("other-node config leaked into union: %v", merged)
			}
		})
	}
}

func TestHostnameChange(t *testing.T) {
	localLabeled := testConfig("local", "ns", testLabelValue, hostnameSelector(testHostname))
	unlabeled := testConfig("unlabeled", "ns", "", unlabeledSelector())

	changedLabels := map[string]string{kubernetesHostnameLabel: "new-hostname.example.org"}
	changed := testConfig("changed", "ns", testLabelValue, hostnameSelector("new-hostname.example.org"))
	merged, err := mergeFRRConfigurations(
		[]frrk8sv1beta1.FRRConfiguration{localLabeled, changed},
		[]frrk8sv1beta1.FRRConfiguration{unlabeled},
		changedLabels, testLabelKey, testLabelValue, nil)
	if err != nil {
		t.Fatal(err)
	}
	selected, err := configsForNode(merged, changedLabels)
	if err != nil {
		t.Fatal(err)
	}
	if len(selected) != 2 {
		t.Fatalf("hostname change selected %d configs, want changed and unlabeled", len(selected))
	}

}

func TestHostnameCollisionOwnLabelOnly(t *testing.T) {
	// Two nodes erroneously share kubernetes.io/hostname. A legacy
	// namespace-wide list would select both per-node configs on both nodes.
	// Duplicate hostnames violate the documented precondition and are
	// unsupported. The two-cache design deliberately keeps own-label-only
	// delivery in that case: the local OVN-labeled config plus unlabeled
	// configs.
	collidingLabels := map[string]string{
		kubernetesHostnameLabel:          testHostname,
		"node-role.kubernetes.io/worker": "",
	}
	local := testConfig("local", "ns", testLabelValue, hostnameSelector(testHostname))
	other := testConfig("other", "ns", testOtherNode, hostnameSelector(testHostname))
	unlabeled := testConfig("unlabeled", "ns", "", unlabeledSelector())

	primary := []frrk8sv1beta1.FRRConfiguration{local}
	fallback := []frrk8sv1beta1.FRRConfiguration{unlabeled}
	merged, err := mergeFRRConfigurations(primary, fallback, collidingLabels, testLabelKey, testLabelValue, nil)
	if err != nil {
		t.Fatal(err)
	}
	selected, err := configsForNode(merged, collidingLabels)
	if err != nil {
		t.Fatal(err)
	}
	got := configNames(selected)
	want := []string{"local", "unlabeled"}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Fatalf("two-cache collision selection differs (-want +got):\n%s", diff)
	}

	// Equivalence baseline: a single cache observing exactly the two selector
	// populations selects the same set as the two-cache union.
	visible := append([]frrk8sv1beta1.FRRConfiguration{}, primary...)
	visible = append(visible, fallback...)
	visibleSelected, err := configsForNode(visible, collidingLabels)
	if err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff(configNames(visibleSelected), got); diff != "" {
		t.Fatalf("two-cache union differs from the visible single-cache list (-want +got):\n%s", diff)
	}

	// The legacy namespace-wide list also selects the other node's config
	// because both nodes share the hostname. This intentional difference is
	// the documented consequence of violating the hostname-uniqueness
	// precondition.
	legacy, err := configsForNode([]frrk8sv1beta1.FRRConfiguration{local, other, unlabeled}, collidingLabels)
	if err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff([]string{"local", "other", "unlabeled"}, configNames(legacy)); diff != "" {
		t.Fatalf("legacy full-list collision baseline changed (-want +got):\n%s", diff)
	}
}

func configNames(configs []frrk8sv1beta1.FRRConfiguration) []string {
	names := make([]string, 0, len(configs))
	for _, cfg := range configs {
		names = append(names, cfg.Name)
	}
	sort.Strings(names)
	return names
}

func TestListConfigsTwoCacheAndSecrets(t *testing.T) {
	ctx := context.Background()
	if err := logging.InitWithWriter(&bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
		Name:   testNode,
		Labels: testNodeLabels(),
	}}
	localLabeled := testConfig("local", "ns", testLabelValue, hostnameSelector(testHostname))
	unlabeled := testConfig("unlabeled", "ns", "", unlabeledSelector())
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "bgp-password", Namespace: "ns"}}

	scheme := runtime.NewScheme()
	if err := frrk8sv1beta1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	primaryClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(node, &localLabeled, secret).Build()
	fallbackClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(&unlabeled).Build()
	r := &FRRConfigurationReconciler{
		Client:                primaryClient,
		NodeName:              testNode,
		Namespace:             "ns",
		OVNScopedCacheEnabled: true,
		FallbackReader:        fallbackClient,
		NodeLabelKey:          testLabelKey,
		NodeLabelValue:        testLabelValue,
	}

	configs, err := r.listConfigs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(configs) != 2 {
		t.Fatalf("got %d configs, want local and unlabeled", len(configs))
	}
	if got := testutil.ToFloat64(frrConfigCacheObjects.WithLabelValues("primary")); got != 1 {
		t.Fatalf("primary cache metric = %v, want 1", got)
	}
	if got := testutil.ToFloat64(frrConfigCacheObjects.WithLabelValues("fallback")); got != 1 {
		t.Fatalf("fallback cache metric = %v, want 1", got)
	}

	secrets, err := r.getSecrets(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, found := secrets[secret.Name]; !found {
		t.Fatal("secret update path must keep using the manager cache")
	}
}

func TestListConfigsDisabledUsesSingleCache(t *testing.T) {
	ctx := context.Background()
	unlabeled := testConfig("unlabeled", "ns", "", unlabeledSelector())
	scheme := runtime.NewScheme()
	if err := frrk8sv1beta1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	r := &FRRConfigurationReconciler{
		Client:    fake.NewClientBuilder().WithScheme(scheme).WithObjects(&unlabeled).Build(),
		Namespace: "ns",
	}
	configs, err := r.listConfigs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(configs) != 1 {
		t.Fatalf("got %d configs, want 1", len(configs))
	}
}

func TestMergeFRRConfigurationsOverlappingWatches(t *testing.T) {
	for _, test := range []struct {
		name         string
		moveToLabel  bool
		labelOnly    bool
		recreate     bool
		wantAPIReads int
	}{
		{name: "remove label and change spec"},
		{name: "add label and change spec", moveToLabel: true},
		{name: "remove label only", labelOnly: true, wantAPIReads: 1},
		{name: "add label only", moveToLabel: true, labelOnly: true, wantAPIReads: 1},
		{name: "recreate with tied creation timestamps", recreate: true, wantAPIReads: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			old := testConfig("transition", "ns", testLabelValue, hostnameSelector(testHostname))
			old.UID = "old"
			old.Generation = 4
			old.CreationTimestamp = metav1.NewTime(time.Unix(100, 0))
			old.Spec.BGP.Routers = []frrk8sv1beta1.Router{{ASN: 64512, Prefixes: []string{"192.0.2.0/24"}}}

			current := old.DeepCopy()
			current.Labels = nil
			if !test.labelOnly {
				current.Generation = 5
				current.Spec.BGP.Routers[0].Prefixes = nil
			}
			if test.recreate {
				current.Generation = 1
				current.UID = "new"
			}
			primary, fallback := &old, current
			if test.moveToLabel {
				current.Labels, old.Labels = old.Labels, nil
				primary, fallback = current, &old
			}

			reads := 0
			merged, err := mergeFRRConfigurations(
				[]frrk8sv1beta1.FRRConfiguration{*primary}, []frrk8sv1beta1.FRRConfiguration{*fallback},
				testNodeLabels(), testLabelKey, testLabelValue,
				func(key types.NamespacedName) (*frrk8sv1beta1.FRRConfiguration, error) {
					reads++
					if key.Name != current.Name || key.Namespace != current.Namespace {
						t.Fatalf("unexpected read for %s", key)
					}
					return current, nil
				})
			if err != nil {
				t.Fatal(err)
			}
			if reads != test.wantAPIReads {
				t.Fatalf("read %d times, want %d", reads, test.wantAPIReads)
			}
			if diff := cmp.Diff([]frrk8sv1beta1.FRRConfiguration{*current}, merged); diff != "" {
				t.Fatalf("merged stale configuration (-want +got):\n%s", diff)
			}
		})
	}
}

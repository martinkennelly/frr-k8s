// SPDX-License-Identifier:Apache-2.0

package controller

import (
	"testing"

	frrk8sv1beta1 "github.com/metallb/frr-k8s/api/v1beta1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

func cacheTestConfig(name string, uid types.UID, generation int64, selector metav1.LabelSelector) frrk8sv1beta1.FRRConfiguration {
	return frrk8sv1beta1.FRRConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", UID: uid, Generation: generation},
		Spec:       frrk8sv1beta1.FRRConfigurationSpec{NodeSelector: selector},
	}
}

func validSelector(hostname string) metav1.LabelSelector {
	return metav1.LabelSelector{MatchLabels: map[string]string{"kubernetes.io/hostname": hostname}}
}

func invalidSelector() metav1.LabelSelector {
	return metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{
		Key:      "environment",
		Operator: metav1.LabelSelectorOperator("Invalid"),
	}}}
}

func countingCache(calls *int) *selectorValidationCache {
	return &selectorValidationCache{validateFn: func(selector *metav1.LabelSelector) error {
		*calls++
		return validateNodeSelector(selector)
	}}
}

func TestSelectorValidationCacheReusesValidation(t *testing.T) {
	configs := []frrk8sv1beta1.FRRConfiguration{
		cacheTestConfig("a", types.UID("a-uid"), 1, validSelector("node-a")),
		cacheTestConfig("b", types.UID("b-uid"), 1, validSelector("node-b")),
	}
	calls := 0
	cache := countingCache(&calls)

	for i := 0; i < 3; i++ {
		matching, err := configsForNodeWithCache(configs, map[string]string{"kubernetes.io/hostname": "node-a"}, cache)
		if err != nil {
			t.Fatalf("call %d: unexpected error: %v", i, err)
		}
		if len(matching) != 1 || matching[0].Name != "a" {
			t.Fatalf("call %d: expected only config a to match, got %d", i, len(matching))
		}
	}
	if calls != len(configs) {
		t.Fatalf("expected %d validations for the first pass only, got %d", len(configs), calls)
	}
}

func TestSelectorValidationCacheRevalidatesOnGenerationChange(t *testing.T) {
	configs := []frrk8sv1beta1.FRRConfiguration{
		cacheTestConfig("a", types.UID("a-uid"), 1, validSelector("node-a")),
	}
	calls := 0
	cache := countingCache(&calls)
	nodeLabels := map[string]string{"kubernetes.io/hostname": "node-a"}

	if _, err := configsForNodeWithCache(configs, nodeLabels, cache); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	configs[0].Spec.NodeSelector = invalidSelector()
	configs[0].Generation = 2
	if _, err := configsForNodeWithCache(configs, nodeLabels, cache); err == nil {
		t.Fatal("expected the changed selector to be revalidated and rejected")
	}

	configs[0].Spec.NodeSelector = validSelector("node-a")
	configs[0].Generation = 3
	if _, err := configsForNodeWithCache(configs, nodeLabels, cache); err != nil {
		t.Fatalf("unexpected error after fixing the selector: %v", err)
	}
	if calls != 3 {
		t.Fatalf("expected one validation per generation, got %d", calls)
	}
}

func TestSelectorValidationCacheRevalidatesRecreatedConfig(t *testing.T) {
	configs := []frrk8sv1beta1.FRRConfiguration{
		cacheTestConfig("a", types.UID("first-uid"), 1, validSelector("node-a")),
	}
	calls := 0
	cache := countingCache(&calls)
	nodeLabels := map[string]string{"kubernetes.io/hostname": "node-a"}

	if _, err := configsForNodeWithCache(configs, nodeLabels, cache); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// A delete/recreate reuses the namespace/name but receives a new UID and
	// restarts at generation 1.
	configs[0].UID = types.UID("second-uid")
	if _, err := configsForNodeWithCache(configs, nodeLabels, cache); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if calls != 2 {
		t.Fatalf("expected the recreated configuration to be revalidated, got %d calls", calls)
	}
}

func TestSelectorValidationCachePrunesDeletedConfigs(t *testing.T) {
	configs := []frrk8sv1beta1.FRRConfiguration{
		cacheTestConfig("a", types.UID("a-uid"), 1, validSelector("node-a")),
		cacheTestConfig("b", types.UID("b-uid"), 1, validSelector("node-b")),
	}
	calls := 0
	cache := countingCache(&calls)
	nodeLabels := map[string]string{"kubernetes.io/hostname": "node-a"}

	if _, err := configsForNodeWithCache(configs, nodeLabels, cache); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(cache.entries) != 2 {
		t.Fatalf("expected 2 cache entries, got %d", len(cache.entries))
	}

	if _, err := configsForNodeWithCache(configs[:1], nodeLabels, cache); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(cache.entries) != 1 {
		t.Fatalf("expected the deleted configuration to be pruned, got %d entries", len(cache.entries))
	}

	if _, err := configsForNodeWithCache(configs, nodeLabels, cache); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if calls != 3 {
		t.Fatalf("expected the re-added configuration to be validated again, got %d calls", calls)
	}
}

func TestSelectorValidationCacheRetainsEntriesOnValidationError(t *testing.T) {
	configs := []frrk8sv1beta1.FRRConfiguration{
		cacheTestConfig("valid", types.UID("valid-uid"), 1, validSelector("node-a")),
		cacheTestConfig("invalid", types.UID("invalid-uid"), 1, invalidSelector()),
	}
	calls := 0
	cache := countingCache(&calls)
	nodeLabels := map[string]string{"kubernetes.io/hostname": "node-a"}

	if _, err := configsForNodeWithCache(configs, nodeLabels, cache); err == nil {
		t.Fatal("expected the invalid selector to be rejected")
	}
	if calls != 2 {
		t.Fatalf("expected both configurations to be validated once, got %d calls", calls)
	}

	configs[1].Spec.NodeSelector = validSelector("node-b")
	configs[1].Generation = 2
	if _, err := configsForNodeWithCache(configs, nodeLabels, cache); err != nil {
		t.Fatalf("unexpected error after fixing the selector: %v", err)
	}
	if calls != 3 {
		t.Fatalf("expected only the fixed configuration to be revalidated, got %d calls", calls)
	}
}

func TestSelectorValidationCacheClear(t *testing.T) {
	configs := []frrk8sv1beta1.FRRConfiguration{
		cacheTestConfig("a", types.UID("a-uid"), 1, validSelector("node-a")),
	}
	calls := 0
	cache := countingCache(&calls)
	nodeLabels := map[string]string{"kubernetes.io/hostname": "node-a"}

	if _, err := configsForNodeWithCache(configs, nodeLabels, cache); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	cache.clear()
	if len(cache.entries) != 0 {
		t.Fatalf("expected the cache to be empty, got %d entries", len(cache.entries))
	}

	if _, err := configsForNodeWithCache(configs, nodeLabels, cache); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if calls != 2 {
		t.Fatalf("expected the configuration to be validated again after clear, got %d calls", calls)
	}
}

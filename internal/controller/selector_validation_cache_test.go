// SPDX-License-Identifier:Apache-2.0

package controller

import (
	"fmt"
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

func expressionSelector(hostname string) metav1.LabelSelector {
	return metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{
		Key:      "kubernetes.io/hostname",
		Operator: metav1.LabelSelectorOpIn,
		Values:   []string{hostname},
	}}}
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

func countingMatchCache(calls *int) *selectorValidationCache {
	return &selectorValidationCache{matchFn: func(selector *metav1.LabelSelector, nodeLabels map[string]string) (bool, error) {
		*calls++
		return nodeSelectorMatches(selector, nodeLabels)
	}}
}

func TestSelectorMatchCacheReusesMatches(t *testing.T) {
	configs := []frrk8sv1beta1.FRRConfiguration{
		cacheTestConfig("a", types.UID("a-uid"), 1, expressionSelector("node-a")),
		cacheTestConfig("b", types.UID("b-uid"), 1, expressionSelector("node-b")),
	}
	calls := 0
	cache := countingMatchCache(&calls)
	nodeLabels := map[string]string{"kubernetes.io/hostname": "node-a"}

	for i := 0; i < 3; i++ {
		matching, err := configsForNodeWithCache(configs, nodeLabels, cache)
		if err != nil {
			t.Fatalf("call %d: unexpected error: %v", i, err)
		}
		if len(matching) != 1 || matching[0].Name != "a" {
			t.Fatalf("call %d: expected only config a to match, got %d", i, len(matching))
		}
	}
	if calls != len(configs) {
		t.Fatalf("expected %d match evaluations for the first pass only, got %d", len(configs), calls)
	}
}

func TestSelectorMatchCacheInvalidatesOnNodeLabelChange(t *testing.T) {
	configs := []frrk8sv1beta1.FRRConfiguration{
		cacheTestConfig("a", types.UID("a-uid"), 1, expressionSelector("node-a")),
	}
	calls := 0
	cache := countingMatchCache(&calls)

	matching, err := configsForNodeWithCache(configs, map[string]string{"kubernetes.io/hostname": "node-a"}, cache)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(matching) != 1 {
		t.Fatalf("expected config a to match node-a, got %d", len(matching))
	}

	matching, err = configsForNodeWithCache(configs, map[string]string{"kubernetes.io/hostname": "node-b"}, cache)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(matching) != 0 {
		t.Fatalf("expected config a not to match node-b, got %d", len(matching))
	}

	matching, err = configsForNodeWithCache(configs, map[string]string{"kubernetes.io/hostname": "node-a"}, cache)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(matching) != 1 {
		t.Fatalf("expected config a to match node-a again, got %d", len(matching))
	}
	if calls != 3 {
		t.Fatalf("expected one match evaluation per node-label identity, got %d", calls)
	}
}

func TestSelectorMatchCacheRecomputesOnGenerationChange(t *testing.T) {
	configs := []frrk8sv1beta1.FRRConfiguration{
		cacheTestConfig("a", types.UID("a-uid"), 1, expressionSelector("node-a")),
	}
	calls := 0
	cache := countingMatchCache(&calls)
	nodeLabels := map[string]string{"kubernetes.io/hostname": "node-a"}

	if _, err := configsForNodeWithCache(configs, nodeLabels, cache); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	configs[0].Spec.NodeSelector = expressionSelector("node-b")
	configs[0].Generation = 2
	matching, err := configsForNodeWithCache(configs, nodeLabels, cache)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(matching) != 0 {
		t.Fatalf("expected the changed selector not to match, got %d", len(matching))
	}

	configs[0].Spec.NodeSelector = expressionSelector("node-a")
	configs[0].Generation = 3
	matching, err = configsForNodeWithCache(configs, nodeLabels, cache)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(matching) != 1 {
		t.Fatalf("expected the restored selector to match, got %d", len(matching))
	}
	if calls != 3 {
		t.Fatalf("expected one match evaluation per generation, got %d", calls)
	}
}

func TestSelectorMatchCacheClear(t *testing.T) {
	configs := []frrk8sv1beta1.FRRConfiguration{
		cacheTestConfig("a", types.UID("a-uid"), 1, expressionSelector("node-a")),
	}
	calls := 0
	cache := countingMatchCache(&calls)
	nodeLabels := map[string]string{"kubernetes.io/hostname": "node-a"}

	if _, err := configsForNodeWithCache(configs, nodeLabels, cache); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	cache.clear()
	if _, err := configsForNodeWithCache(configs, nodeLabels, cache); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if calls != 2 {
		t.Fatalf("expected clear to force re-evaluation, got %d calls", calls)
	}
}

func TestSelectorMatchCacheCachesMatchErrors(t *testing.T) {
	configs := []frrk8sv1beta1.FRRConfiguration{
		cacheTestConfig("a", types.UID("a-uid"), 1, expressionSelector("node-a")),
	}
	calls := 0
	cache := &selectorValidationCache{matchFn: func(selector *metav1.LabelSelector, nodeLabels map[string]string) (bool, error) {
		calls++
		return false, fmt.Errorf("match failure")
	}}
	nodeLabels := map[string]string{"kubernetes.io/hostname": "node-a"}

	for i := 0; i < 2; i++ {
		if _, err := configsForNodeWithCache(configs, nodeLabels, cache); err == nil {
			t.Fatalf("call %d: expected the match error", i)
		}
	}
	if calls != 1 {
		t.Fatalf("expected the match error to be cached, got %d calls", calls)
	}
}

func TestSelectorMatchCacheBypassesUnidentifiedConfigs(t *testing.T) {
	configs := []frrk8sv1beta1.FRRConfiguration{
		cacheTestConfig("no-uid", "", 1, expressionSelector("node-a")),
		cacheTestConfig("no-generation", types.UID("uid"), 0, expressionSelector("node-a")),
	}
	calls := 0
	cache := countingMatchCache(&calls)
	nodeLabels := map[string]string{"kubernetes.io/hostname": "node-a"}

	for i := 0; i < 2; i++ {
		matching, err := configsForNodeWithCache(configs, nodeLabels, cache)
		if err != nil {
			t.Fatalf("call %d: unexpected error: %v", i, err)
		}
		if len(matching) != len(configs) {
			t.Fatalf("call %d: expected both configs to match, got %d", i, len(matching))
		}
	}
	if calls != 2*len(configs) {
		t.Fatalf("expected unidentified configs to bypass the match cache, got %d calls", calls)
	}
}

func TestSelectorMatchCacheDisableKnob(t *testing.T) {
	configs := []frrk8sv1beta1.FRRConfiguration{
		cacheTestConfig("a", types.UID("a-uid"), 1, expressionSelector("node-a")),
	}
	calls := 0
	cache := countingMatchCache(&calls)
	cache.disableMatchCache = true
	nodeLabels := map[string]string{"kubernetes.io/hostname": "node-a"}

	for i := 0; i < 2; i++ {
		if _, err := configsForNodeWithCache(configs, nodeLabels, cache); err != nil {
			t.Fatalf("call %d: unexpected error: %v", i, err)
		}
	}
	if calls != 2 {
		t.Fatalf("expected the disable knob to force re-evaluation, got %d calls", calls)
	}
}

func TestSelectorMatchCacheBypassesExactLabelSelectors(t *testing.T) {
	configs := []frrk8sv1beta1.FRRConfiguration{
		cacheTestConfig("a", types.UID("a-uid"), 1, validSelector("node-a")),
	}
	calls := 0
	cache := countingMatchCache(&calls)
	nodeLabels := map[string]string{"kubernetes.io/hostname": "node-a"}

	for i := 0; i < 2; i++ {
		matching, err := configsForNodeWithCache(configs, nodeLabels, cache)
		if err != nil {
			t.Fatalf("call %d: unexpected error: %v", i, err)
		}
		if len(matching) != 1 {
			t.Fatalf("call %d: expected config a to match, got %d", i, len(matching))
		}
	}
	// The exact-label fast path is cheaper than a UID-keyed lookup, so it
	// must not populate or consult the match cache.
	if calls != 2 {
		t.Fatalf("expected exact-label selectors to bypass the match cache, got %d calls", calls)
	}
	if len(cache.matchEntries) != 0 {
		t.Fatalf("expected no match entries for exact-label selectors, got %d", len(cache.matchEntries))
	}
}

func TestSelectorMatchCachePrunesDeletedConfigs(t *testing.T) {
	configs := []frrk8sv1beta1.FRRConfiguration{
		cacheTestConfig("a", types.UID("a-uid"), 1, expressionSelector("node-a")),
		cacheTestConfig("b", types.UID("b-uid"), 1, expressionSelector("node-b")),
	}
	cache := &selectorValidationCache{}
	nodeLabels := map[string]string{"kubernetes.io/hostname": "node-a"}

	if _, err := configsForNodeWithCache(configs, nodeLabels, cache); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(cache.matchEntries) != 2 {
		t.Fatalf("expected 2 match entries, got %d", len(cache.matchEntries))
	}

	if _, err := configsForNodeWithCache(configs[:1], nodeLabels, cache); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(cache.matchEntries) != 1 {
		t.Fatalf("expected the deleted config's match entry to be pruned, got %d", len(cache.matchEntries))
	}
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

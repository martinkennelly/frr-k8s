// SPDX-License-Identifier:Apache-2.0

package controller

import (
	"fmt"
	"testing"

	frrk8sv1beta1 "github.com/metallb/frr-k8s/api/v1beta1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func BenchmarkConfigsForNodeThreeThousandNodes(b *testing.B) {
	configs := benchmarkFRRConfigurations()
	nodeLabels := map[string]string{corev1.LabelHostname: "sim-host-1500"}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		matching, err := configsForNode(configs, nodeLabels)
		if err != nil {
			b.Fatal(err)
		}
		if len(matching) != 2 {
			b.Fatalf("expected 2 matching configurations, got %d", len(matching))
		}
	}
}

func BenchmarkConfigsForNodeThreeThousandNodesCached(b *testing.B) {
	configs := benchmarkFRRConfigurations()
	nodeLabels := map[string]string{corev1.LabelHostname: "sim-host-1500"}
	cache := &selectorValidationCache{}
	if _, err := configsForNodeWithCache(configs, nodeLabels, cache); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		matching, err := configsForNodeWithCache(configs, nodeLabels, cache)
		if err != nil {
			b.Fatal(err)
		}
		if len(matching) != 2 {
			b.Fatalf("expected 2 matching configurations, got %d", len(matching))
		}
	}
}

func BenchmarkConfigsForNodeThreeThousandNodesShallow(b *testing.B) {
	configs := benchmarkFRRConfigurations()
	nodeLabels := map[string]string{corev1.LabelHostname: "sim-host-1500"}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		matching, err := configsForNodeWithCache(configs, nodeLabels, nil)
		if err != nil {
			b.Fatal(err)
		}
		if len(matching) != 2 {
			b.Fatalf("expected 2 matching configurations, got %d", len(matching))
		}
	}
}

func BenchmarkConfigsForNode750Matching(b *testing.B) {
	configs := make([]frrk8sv1beta1.FRRConfiguration, 0, 752)
	for i := range 750 {
		cfg := a049CacheTestConfig(fmt.Sprintf("cfg-%d", i), fmt.Sprintf("uid-%d", i), 1)
		cfg.Spec.NodeSelector = validSelector("node-a")
		configs = append(configs, cfg)
	}
	for i := range 2 {
		cfg := a049CacheTestConfig(fmt.Sprintf("generic-%d", i), fmt.Sprintf("uid-generic-%d", i), 1)
		cfg.Spec.NodeSelector = metav1.LabelSelector{}
		configs = append(configs, cfg)
	}
	nodeLabels := map[string]string{corev1.LabelHostname: "node-a"}
	for _, copyMatches := range []bool{true, false} {
		cache := &selectorValidationCache{}
		if _, err := configsForNodeWithCacheAndCopy(configs, nodeLabels, cache, copyMatches); err != nil {
			b.Fatal(err)
		}
		b.Run(fmt.Sprintf("copy=%t", copyMatches), func(b *testing.B) {
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				matching, err := configsForNodeWithCacheAndCopy(configs, nodeLabels, cache, copyMatches)
				if err != nil {
					b.Fatal(err)
				}
				if len(matching) != 752 {
					b.Fatalf("expected 752 matching configurations, got %d", len(matching))
				}
			}
		})
	}
}

func BenchmarkConfigsForNode750MatchingSelectorCache(b *testing.B) {
	configs := make([]frrk8sv1beta1.FRRConfiguration, 0, 752)
	for i := range 750 {
		cfg := a049CacheTestConfig(fmt.Sprintf("cfg-%d", i), fmt.Sprintf("uid-%d", i), 1)
		cfg.Spec.NodeSelector = validSelector("node-a")
		configs = append(configs, cfg)
	}
	for i := range 2 {
		cfg := a049CacheTestConfig(fmt.Sprintf("generic-%d", i), fmt.Sprintf("uid-generic-%d", i), 1)
		cfg.Spec.NodeSelector = metav1.LabelSelector{}
		configs = append(configs, cfg)
	}
	nodeLabels := map[string]string{corev1.LabelHostname: "node-a"}
	for _, matchCache := range []bool{false, true} {
		cache := &selectorValidationCache{disableMatchCache: !matchCache}
		if _, err := configsForNodeWithCache(configs, nodeLabels, cache); err != nil {
			b.Fatal(err)
		}
		b.Run(fmt.Sprintf("matchCache=%t", matchCache), func(b *testing.B) {
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				matching, err := configsForNodeWithCache(configs, nodeLabels, cache)
				if err != nil {
					b.Fatal(err)
				}
				if len(matching) != 752 {
					b.Fatalf("expected 752 matching configurations, got %d", len(matching))
				}
			}
		})
	}
}

func BenchmarkConfigsForNode750ExpressionSelectorCache(b *testing.B) {
	configs := make([]frrk8sv1beta1.FRRConfiguration, 0, 752)
	for i := range 750 {
		cfg := a049CacheTestConfig(fmt.Sprintf("cfg-%d", i), fmt.Sprintf("uid-%d", i), 1)
		cfg.Spec.NodeSelector = expressionSelector("node-a")
		configs = append(configs, cfg)
	}
	for i := range 2 {
		cfg := a049CacheTestConfig(fmt.Sprintf("generic-%d", i), fmt.Sprintf("uid-generic-%d", i), 1)
		cfg.Spec.NodeSelector = metav1.LabelSelector{}
		configs = append(configs, cfg)
	}
	nodeLabels := map[string]string{corev1.LabelHostname: "node-a"}
	for _, matchCache := range []bool{false, true} {
		cache := &selectorValidationCache{disableMatchCache: !matchCache}
		if _, err := configsForNodeWithCache(configs, nodeLabels, cache); err != nil {
			b.Fatal(err)
		}
		b.Run(fmt.Sprintf("matchCache=%t", matchCache), func(b *testing.B) {
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				matching, err := configsForNodeWithCache(configs, nodeLabels, cache)
				if err != nil {
					b.Fatal(err)
				}
				if len(matching) != 752 {
					b.Fatalf("expected 752 matching configurations, got %d", len(matching))
				}
			}
		})
	}
}

func benchmarkFRRConfigurations() []frrk8sv1beta1.FRRConfiguration {
	configs := make([]frrk8sv1beta1.FRRConfiguration, 0, 6000)
	for node := 0; node < 3000; node++ {
		hostname := fmt.Sprintf("sim-host-%d", node)
		for advertisement := 0; advertisement < 2; advertisement++ {
			configs = append(configs, frrk8sv1beta1.FRRConfiguration{
				ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("config-%d-%d", node, advertisement)},
				Spec: frrk8sv1beta1.FRRConfigurationSpec{NodeSelector: metav1.LabelSelector{MatchLabels: map[string]string{
					corev1.LabelHostname: hostname,
				}}},
			})
		}
	}
	return configs
}

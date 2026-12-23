// SPDX-License-Identifier:Apache-2.0

package webhooks

import (
	"fmt"
	"testing"

	"github.com/metallb/frr-k8s/api/v1beta1"
	"github.com/metallb/frr-k8s/internal/controller"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	toolscache "k8s.io/client-go/tools/cache"
)

// BenchmarkValidateConfigConversionCacheScale measures the indexed admission
// path with the per-generation conversion cache enabled. Each configuration
// carries a UID and generation so the cache is exercised.
func BenchmarkValidateConfigConversionCacheScale(b *testing.B) {
	nodes := generateHostnameNodes(120)
	for _, perNode := range []int{100, 250, 500, 750, 1000} {
		configs := generatePerNodeFRRConfigurations(nodes, perNode)
		for i := range configs {
			configs[i].UID = types.UID(fmt.Sprintf("uid-cache-%d-%d", perNode, i))
			configs[i].Generation = 1
		}
		indexer := toolscache.NewIndexer(toolscache.MetaNamespaceKeyFunc, toolscache.Indexers{hostnameIndexName: hostnameIndexFunc})
		for i := range configs {
			if err := indexer.Add(&configs[i]); err != nil {
				b.Fatalf("adding config to indexer: %v", err)
			}
		}

		originalGetNodes := getNodes
		originalGetFRRConfigurations := getFRRConfigurations
		originalValidate := Validate
		originalIndexer := hostnameIndexer

		getNodes = func() ([]corev1.Node, error) { return nodes, nil }
		getFRRConfigurations = func() (*v1beta1.FRRConfigurationList, error) {
			return &v1beta1.FRRConfigurationList{Items: configs}, nil
		}
		Validate = controller.Validate
		hostnameIndexer = indexer

		testConfig := &v1beta1.FRRConfiguration{
			ObjectMeta: metav1.ObjectMeta{Name: "test-config", Namespace: "default"},
			Spec: v1beta1.FRRConfigurationSpec{
				NodeSelector: metav1.LabelSelector{MatchLabels: map[string]string{hostnameLabel: "node-0"}},
				BGP: v1beta1.BGPConfig{Routers: []v1beta1.Router{{
					ASN:       65001,
					ID:        "192.168.1.1",
					Neighbors: []v1beta1.Neighbor{{ASN: 65002, Address: "192.168.1.2"}},
					Prefixes:  []string{"192.168.1.0/24"},
				}}},
			},
		}

		b.Run(fmt.Sprintf("perNode=%d", perNode), func(b *testing.B) {
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				if _, err := validateConfig(testConfig); err != nil {
					b.Fatalf("validation failed: %v", err)
				}
			}
		})

		getNodes = originalGetNodes
		getFRRConfigurations = originalGetFRRConfigurations
		Validate = originalValidate
		hostnameIndexer = originalIndexer
	}
}

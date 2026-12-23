// SPDX-License-Identifier:Apache-2.0

package webhooks

import (
	"fmt"
	"testing"

	"github.com/metallb/frr-k8s/api/v1beta1"
	"github.com/metallb/frr-k8s/internal/controller"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	toolscache "k8s.io/client-go/tools/cache"
	"k8s.io/utils/ptr"
)

func BenchmarkValidateConfig(b *testing.B) {
	benchmarkValidateConfig(b, 100, 20)
}

// BenchmarkValidateConfigLargeCluster covers clusters with more distinct
// per-node selectors than a small selector cache can hold, where every
// admission scans the selectors of all existing configurations.
func BenchmarkValidateConfigLargeCluster(b *testing.B) {
	benchmarkValidateConfig(b, 1000, 3)
}

// BenchmarkValidateConfigHostnameIndex models the B-011 per-node shape: 120
// nodes, 100 hostname-scoped configs per node plus two generic configs, and
// an incoming hostname-scoped config. It compares the default full-list path
// with the hostname-index candidate path.
func BenchmarkValidateConfigHostnameIndex(b *testing.B) {
	nodes := generateHostnameNodes(120)
	configs := generatePerNodeFRRConfigurations(nodes, 100)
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
	b.Cleanup(func() {
		getNodes = originalGetNodes
		getFRRConfigurations = originalGetFRRConfigurations
		Validate = originalValidate
		hostnameIndexer = originalIndexer
	})
	getNodes = func() ([]corev1.Node, error) { return nodes, nil }
	getFRRConfigurations = func() (*v1beta1.FRRConfigurationList, error) {
		return &v1beta1.FRRConfigurationList{Items: configs}, nil
	}
	Validate = controller.Validate

	testConfig := &v1beta1.FRRConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: "test-config", Namespace: "default"},
		Spec: v1beta1.FRRConfigurationSpec{
			NodeSelector: metav1.LabelSelector{MatchLabels: map[string]string{hostnameLabel: "node-0"}},
			BGP: v1beta1.BGPConfig{Routers: []v1beta1.Router{{
				ASN:       65001,
				ID:        "192.168.1.1",
				Neighbors: []v1beta1.Neighbor{{ASN: 65002, Address: "192.168.1.2", Port: ptr.To[uint16](179)}},
				Prefixes:  []string{"192.168.1.0/24"},
			}}},
		},
	}

	for _, indexed := range []bool{false, true} {
		b.Run(fmt.Sprintf("index=%t", indexed), func(b *testing.B) {
			if indexed {
				hostnameIndexer = indexer
			} else {
				hostnameIndexer = nil
			}
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				if _, err := validateConfig(testConfig); err != nil {
					b.Fatalf("validation failed: %v", err)
				}
			}
		})
	}
}

func benchmarkValidateConfig(b *testing.B, nodeCount, configsPerNode int) {
	nodes := generateNodes(nodeCount)
	configs := generateFRRConfigurations(nodes, configsPerNode)
	originalGetNodes := getNodes
	originalGetFRRConfigurations := getFRRConfigurations
	originalValidate := Validate

	defer func() {
		getNodes = originalGetNodes
		getFRRConfigurations = originalGetFRRConfigurations
		Validate = originalValidate
	}()

	getNodes = func() ([]corev1.Node, error) {
		return nodes, nil
	}

	getFRRConfigurations = func() (*v1beta1.FRRConfigurationList, error) {
		return &v1beta1.FRRConfigurationList{Items: configs}, nil
	}

	Validate = controller.Validate

	testConfig := &v1beta1.FRRConfiguration{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-config",
			Namespace: "default",
		},
		Spec: v1beta1.FRRConfigurationSpec{
			NodeSelector: metav1.LabelSelector{
				MatchLabels: map[string]string{
					"node-id": "node-0",
				},
			},
			BGP: v1beta1.BGPConfig{
				Routers: []v1beta1.Router{
					{
						ASN: 65001,
						ID:  "192.168.1.1",
						VRF: "",
						Neighbors: []v1beta1.Neighbor{
							{
								ASN:     65002,
								Address: "192.168.1.2",
								Port:    ptr.To[uint16](179),
							},
						},
						Prefixes: []string{"192.168.1.0/24"},
					},
				},
			},
		},
	}

	b.ResetTimer()
	b.ReportAllocs()

	for b.Loop() {
		_, err := validateConfig(testConfig)
		if err != nil {
			b.Fatalf("validation failed: %v", err)
		}
	}
}

func generateNodes(count int) []corev1.Node {
	nodes := make([]corev1.Node, count)
	for i := range count {
		nodes[i] = corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name: fmt.Sprintf("node-%d", i),
				Labels: map[string]string{
					"node-id": fmt.Sprintf("node-%d", i),
				},
			},
		}
	}
	return nodes
}

func generateFRRConfigurations(nodes []corev1.Node, configsPerNode int) []v1beta1.FRRConfiguration {
	totalConfigs := len(nodes) * configsPerNode
	configs := make([]v1beta1.FRRConfiguration, totalConfigs)

	configIndex := 0
	for _, node := range nodes {
		for range configsPerNode {
			configs[configIndex] = v1beta1.FRRConfiguration{
				ObjectMeta: metav1.ObjectMeta{
					Name:      fmt.Sprintf("frr-config-%d", configIndex),
					Namespace: "default",
				},
				Spec: v1beta1.FRRConfigurationSpec{
					NodeSelector: metav1.LabelSelector{
						MatchLabels: node.Labels,
					},
					BGP: v1beta1.BGPConfig{
						Routers: []v1beta1.Router{
							{
								ASN: 65001,
								ID:  "192.168.1.1",
								VRF: "",
								Neighbors: []v1beta1.Neighbor{
									{
										ASN:     65002,
										Address: "192.168.1.2",
										Port:    ptr.To[uint16](179),
									},
								},
								Prefixes: []string{"192.168.1.0/24"},
							},
						},
					},
				},
			}
			configIndex++
		}
	}
	return configs
}

func generateHostnameNodes(count int) []corev1.Node {
	nodes := make([]corev1.Node, count)
	for i := range count {
		nodes[i] = corev1.Node{ObjectMeta: metav1.ObjectMeta{
			Name: fmt.Sprintf("node-%d", i),
			Labels: map[string]string{
				hostnameLabel: fmt.Sprintf("node-%d", i),
				"role":        "worker",
			},
		}}
	}
	return nodes
}

func generatePerNodeFRRConfigurations(nodes []corev1.Node, configsPerNode int) []v1beta1.FRRConfiguration {
	configs := make([]v1beta1.FRRConfiguration, 0, len(nodes)*configsPerNode+2)
	for _, node := range nodes {
		for i := range configsPerNode {
			configs = append(configs, v1beta1.FRRConfiguration{
				ObjectMeta: metav1.ObjectMeta{
					Name:      fmt.Sprintf("%s-cfg-%d", node.Name, i),
					Namespace: "default",
				},
				Spec: v1beta1.FRRConfigurationSpec{
					NodeSelector: metav1.LabelSelector{MatchLabels: map[string]string{
						hostnameLabel: node.Labels[hostnameLabel],
					}},
					BGP: v1beta1.BGPConfig{Routers: []v1beta1.Router{{
						ASN:       65001,
						ID:        "192.168.1.1",
						Neighbors: []v1beta1.Neighbor{{ASN: 65002, Address: "192.168.1.2", Port: ptr.To[uint16](179)}},
						Prefixes:  []string{"192.168.1.0/24"},
					}}},
				},
			})
		}
	}
	for _, name := range []string{"template", "receive"} {
		configs = append(configs, v1beta1.FRRConfiguration{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
			Spec: v1beta1.FRRConfigurationSpec{
				BGP: v1beta1.BGPConfig{Routers: []v1beta1.Router{{
					ASN:       65001,
					ID:        "192.168.1.1",
					Neighbors: []v1beta1.Neighbor{{ASN: 65002, Address: "192.168.1.2", Port: ptr.To[uint16](179)}},
					Prefixes:  []string{"192.168.1.0/24"},
				}}},
			},
		})
	}
	return configs
}

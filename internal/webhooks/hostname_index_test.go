// SPDX-License-Identifier:Apache-2.0

package webhooks

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"net/http"
	"sort"
	"testing"

	"github.com/go-kit/log"
	"github.com/google/go-cmp/cmp"
	"github.com/metallb/frr-k8s/api/v1beta1"
	"github.com/metallb/frr-k8s/internal/controller"
	v1admission "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	toolscache "k8s.io/client-go/tools/cache"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

func newHostnameIndexer(t *testing.T, configs []v1beta1.FRRConfiguration) toolscache.Indexer {
	t.Helper()
	indexer := toolscache.NewIndexer(toolscache.MetaNamespaceKeyFunc, toolscache.Indexers{hostnameIndexName: hostnameIndexFunc})
	for i := range configs {
		if err := indexer.Add(&configs[i]); err != nil {
			t.Fatalf("adding config to indexer: %v", err)
		}
	}
	return indexer
}

func TestHostnameIndexFunc(t *testing.T) {
	tests := []struct {
		name string
		obj  any
		want []string
	}{
		{
			name: "hostname match label",
			obj: &v1beta1.FRRConfiguration{Spec: v1beta1.FRRConfigurationSpec{
				NodeSelector: metav1.LabelSelector{MatchLabels: map[string]string{hostnameLabel: "node-0"}},
			}},
			want: []string{"host:node-0"},
		},
		{
			name: "hostname plus other labels",
			obj: &v1beta1.FRRConfiguration{Spec: v1beta1.FRRConfigurationSpec{
				NodeSelector: metav1.LabelSelector{MatchLabels: map[string]string{hostnameLabel: "node-1", "role": "worker"}},
			}},
			want: []string{"host:node-1"},
		},
		{
			name: "empty hostname match label",
			obj: &v1beta1.FRRConfiguration{Spec: v1beta1.FRRConfigurationSpec{
				NodeSelector: metav1.LabelSelector{MatchLabels: map[string]string{hostnameLabel: ""}},
			}},
			want: []string{"host:"},
		},
		{
			name: "no hostname match label is generic",
			obj: &v1beta1.FRRConfiguration{Spec: v1beta1.FRRConfigurationSpec{
				NodeSelector: metav1.LabelSelector{MatchLabels: map[string]string{"role": "worker"}},
			}},
			want: []string{genericBucket},
		},
		{
			name: "hostname match expression is generic",
			obj: &v1beta1.FRRConfiguration{Spec: v1beta1.FRRConfigurationSpec{
				NodeSelector: metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{
					Key: hostnameLabel, Operator: metav1.LabelSelectorOpIn, Values: []string{"node-0"},
				}}},
			}},
			want: []string{genericBucket},
		},
		{
			name: "lookup keys",
			obj:  hostnameIndexLookup{genericBucket, "host:node-0", "host:node-1"},
			want: []string{genericBucket, "host:node-0", "host:node-1"},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := hostnameIndexFunc(test.obj)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if diff := cmp.Diff(test.want, got); diff != "" {
				t.Fatalf("unexpected keys (-want +got):\n%s", diff)
			}
		})
	}
	if _, err := hostnameIndexFunc(&corev1.Node{}); err == nil {
		t.Fatal("expected an error for a non-FRRConfiguration object")
	}
}

type groupResult struct {
	Names       map[string][]string
	Warnings    []string
	ValidateErr map[string]string
}

func makeGroupResult(t *testing.T, grouped []nodeAndConfigs, warnings []string) groupResult {
	t.Helper()
	res := groupResult{
		Names:       map[string][]string{},
		Warnings:    warnings,
		ValidateErr: map[string]string{},
	}
	for _, node := range grouped {
		for _, cfg := range node.cfgs.Items {
			res.Names[node.name] = append(res.Names[node.name], cfg.Name)
		}
		sort.Strings(res.Names[node.name])
		if err := controller.Validate(node.cfgs); err != nil {
			res.ValidateErr[node.name] = err.Error()
		} else {
			res.ValidateErr[node.name] = ""
		}
	}
	return res
}

func groupWithFullList(t *testing.T, frrConfig, oldConfig *v1beta1.FRRConfiguration, nodes []corev1.Node, configs []v1beta1.FRRConfiguration) groupResult {
	t.Helper()
	selector, err := getCachedSelector(frrConfig.Spec.NodeSelector)
	if err != nil {
		t.Fatalf("invalid incoming selector: %v", err)
	}
	matching := matchingNodesFor(selector, nodes)
	grouped, warnings := configsForMatchingNodes(frrConfig, oldConfig, matching, &v1beta1.FRRConfigurationList{Items: configs})
	return makeGroupResult(t, grouped, warnings)
}

func groupWithHostnameIndex(t *testing.T, indexer toolscache.Indexer, frrConfig, oldConfig *v1beta1.FRRConfiguration, nodes []corev1.Node) groupResult {
	t.Helper()
	selector, err := getCachedSelector(frrConfig.Spec.NodeSelector)
	if err != nil {
		t.Fatalf("invalid incoming selector: %v", err)
	}
	matching := matchingNodesFor(selector, nodes)
	candidates, err := getCandidateConfigurations(indexer, matching)
	if err != nil {
		t.Fatalf("candidate lookup: %v", err)
	}
	grouped, warnings := configsForMatchingNodes(frrConfig, oldConfig, matching, candidates)
	return makeGroupResult(t, grouped, warnings)
}

func randomNodes(rng *rand.Rand) []corev1.Node {
	hostnames := []string{"alpha", "beta", "shared", "shared", "", ""}
	nodes := make([]corev1.Node, rng.Intn(9))
	for i := range nodes {
		labels := map[string]string{}
		if rng.Intn(5) != 0 {
			labels[hostnameLabel] = hostnames[rng.Intn(len(hostnames))]
		}
		if rng.Intn(2) == 0 {
			labels["role"] = "worker"
		} else {
			labels["role"] = "infra"
		}
		nodes[i] = corev1.Node{ObjectMeta: metav1.ObjectMeta{
			Name:   fmt.Sprintf("node-%d", i),
			Labels: labels,
		}}
	}
	return nodes
}

func randomSelector(rng *rand.Rand, nodes []corev1.Node) metav1.LabelSelector {
	hostnames := []string{"", "alpha", "beta", "shared", "absent"}
	for _, node := range nodes {
		if hostname, ok := node.Labels[hostnameLabel]; ok {
			hostnames = append(hostnames, hostname)
		}
	}
	hostname := func() string { return hostnames[rng.Intn(len(hostnames))] }
	switch rng.Intn(8) {
	case 0:
		return metav1.LabelSelector{}
	case 1:
		return metav1.LabelSelector{MatchLabels: map[string]string{hostnameLabel: hostname()}}
	case 2:
		return metav1.LabelSelector{MatchLabels: map[string]string{hostnameLabel: hostname(), "role": "worker"}}
	case 3:
		return metav1.LabelSelector{MatchLabels: map[string]string{"role": "infra"}}
	case 4:
		return metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{
			Key: hostnameLabel, Operator: metav1.LabelSelectorOpIn, Values: []string{hostname(), hostname()},
		}}}
	case 5:
		return metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{
			Key: "role", Operator: metav1.LabelSelectorOpIn, Values: []string{"worker"},
		}}}
	case 6:
		return metav1.LabelSelector{MatchLabels: map[string]string{"app": "@"}}
	default:
		return metav1.LabelSelector{
			MatchLabels: map[string]string{hostnameLabel: hostname()},
			MatchExpressions: []metav1.LabelSelectorRequirement{{
				Key: "role", Operator: metav1.LabelSelectorOpExists,
			}},
		}
	}
}

func randomConfig(rng *rand.Rand, name string, nodes []corev1.Node) v1beta1.FRRConfiguration {
	cfg := v1beta1.FRRConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: TestNamespace},
		Spec: v1beta1.FRRConfigurationSpec{
			NodeSelector: randomSelector(rng, nodes),
		},
	}
	if rng.Intn(3) == 0 {
		cfg.Spec.BGP.Routers = []v1beta1.Router{{
			ASN:       65001,
			Neighbors: []v1beta1.Neighbor{{ASN: 65002, Address: fmt.Sprintf("10.0.%d.%d", rng.Intn(4), rng.Intn(250)+1)}},
		}}
	}
	if rng.Intn(4) == 0 {
		cfg.Spec.Raw = v1beta1.RawConfig{
			Priority: rng.Intn(10),
			Config:   fmt.Sprintf("router bgp %d\n", 65000+rng.Intn(10)),
		}
	}
	return cfg
}

func TestHostnameIndexEquivalenceProperty(t *testing.T) {
	rng := rand.New(rand.NewSource(20261223))
	for iteration := range 250 {
		nodes := randomNodes(rng)
		configs := make([]v1beta1.FRRConfiguration, rng.Intn(14))
		for i := range configs {
			configs[i] = randomConfig(rng, fmt.Sprintf("cfg-%d", i), nodes)
		}
		incoming := randomConfig(rng, "incoming", nodes)
		if _, err := getCachedSelector(incoming.Spec.NodeSelector); err != nil {
			// Invalid incoming selectors are rejected before grouping; keep the
			// property focused on candidate-set equivalence.
			incoming.Spec.NodeSelector = metav1.LabelSelector{}
		}
		var oldConfig *v1beta1.FRRConfiguration
		if len(configs) > 0 && rng.Intn(3) == 0 {
			old := configs[rng.Intn(len(configs))]
			old.Name = "incoming"
			oldConfig = &old
		}
		indexer := newHostnameIndexer(t, configs)

		full := groupWithFullList(t, &incoming, oldConfig, nodes, configs)
		indexed := groupWithHostnameIndex(t, indexer, &incoming, oldConfig, nodes)
		if diff := cmp.Diff(full, indexed); diff != "" {
			t.Fatalf("iteration %d: indexed path differs from full list (-full +indexed):\n%s", iteration, diff)
		}
	}
}

func TestHostnameIndexHostnameChange(t *testing.T) {
	nodes := []corev1.Node{
		{ObjectMeta: metav1.ObjectMeta{Name: "node-0", Labels: map[string]string{hostnameLabel: "node-0", "role": "worker"}}},
		{ObjectMeta: metav1.ObjectMeta{Name: "node-1", Labels: map[string]string{hostnameLabel: "node-1", "role": "worker"}}},
		{ObjectMeta: metav1.ObjectMeta{Name: "node-2", Labels: map[string]string{hostnameLabel: "shared", "role": "worker"}}},
		{ObjectMeta: metav1.ObjectMeta{Name: "node-3", Labels: map[string]string{hostnameLabel: "shared", "role": "worker"}}},
	}
	oldConfig := v1beta1.FRRConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: "moving", Namespace: TestNamespace},
		Spec: v1beta1.FRRConfigurationSpec{
			NodeSelector: metav1.LabelSelector{MatchLabels: map[string]string{hostnameLabel: "node-0"}},
			BGP: v1beta1.BGPConfig{Routers: []v1beta1.Router{{
				ASN: 65001, Neighbors: []v1beta1.Neighbor{{ASN: 65002, Address: "10.0.0.1"}},
			}}},
		},
	}
	updated := oldConfig.DeepCopy()
	updated.Spec.NodeSelector = metav1.LabelSelector{MatchLabels: map[string]string{hostnameLabel: "node-1"}}
	updated.Spec.BGP.Routers[0].Neighbors[0].EnableGracefulRestart = true

	indexer := newHostnameIndexer(t, []v1beta1.FRRConfiguration{oldConfig})
	full := groupWithFullList(t, updated, &oldConfig, nodes, []v1beta1.FRRConfiguration{oldConfig})
	indexed := groupWithHostnameIndex(t, indexer, updated, &oldConfig, nodes)
	if diff := cmp.Diff(full, indexed); diff != "" {
		t.Fatalf("hostname move differs (-full +indexed):\n%s", diff)
	}
	if _, ok := indexed.Names["node-0"]; ok {
		t.Fatalf("old node must not be validated after hostname change: %v", indexed.Names)
	}
	if diff := cmp.Diff([]string{"moving"}, indexed.Names["node-1"]); diff != "" {
		t.Fatalf("updated config must be validated once on the new node (-want +got):\n%s", diff)
	}
	wantWarning := []string{"Graceful restart configuration changed, it will be available on the next restart"}
	if diff := cmp.Diff(wantWarning, indexed.Warnings); diff != "" {
		t.Fatalf("warning must come from the admission old object exactly once (-want +got):\n%s", diff)
	}

	// A node hostname change must move the candidate bucket.
	nodes[0].Labels[hostnameLabel] = "node-2"
	moving := v1beta1.FRRConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: "moving", Namespace: TestNamespace},
		Spec: v1beta1.FRRConfigurationSpec{
			NodeSelector: metav1.LabelSelector{MatchLabels: map[string]string{hostnameLabel: "node-2"}},
		},
	}
	indexer = newHostnameIndexer(t, []v1beta1.FRRConfiguration{moving})
	full = groupWithFullList(t, &moving, nil, nodes, []v1beta1.FRRConfiguration{moving})
	indexed = groupWithHostnameIndex(t, indexer, &moving, nil, nodes)
	if diff := cmp.Diff(full, indexed); diff != "" {
		t.Fatalf("node hostname change differs (-full +indexed):\n%s", diff)
	}
	if _, ok := indexed.Names["node-0"]; !ok {
		t.Fatalf("config must follow the node's new hostname label: %v", indexed.Names)
	}

	// Duplicate hostnames share a bucket and must match full-list behavior.
	duplicate := v1beta1.FRRConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: "duplicate", Namespace: TestNamespace},
		Spec: v1beta1.FRRConfigurationSpec{
			NodeSelector: metav1.LabelSelector{MatchLabels: map[string]string{hostnameLabel: "shared"}},
		},
	}
	indexer = newHostnameIndexer(t, []v1beta1.FRRConfiguration{duplicate})
	full = groupWithFullList(t, &duplicate, nil, nodes, []v1beta1.FRRConfiguration{duplicate})
	indexed = groupWithHostnameIndex(t, indexer, &duplicate, nil, nodes)
	if diff := cmp.Diff(full, indexed); diff != "" {
		t.Fatalf("duplicate hostnames differ (-full +indexed):\n%s", diff)
	}
	if len(indexed.Names["node-2"]) != 1 || len(indexed.Names["node-3"]) != 1 {
		t.Fatalf("duplicate hostname nodes must both receive the config: %v", indexed.Names)
	}
}

func TestHostnameIndexUpdateDelete(t *testing.T) {
	nodes := []corev1.Node{
		{ObjectMeta: metav1.ObjectMeta{Name: "node-0", Labels: map[string]string{hostnameLabel: "node-0"}}},
		{ObjectMeta: metav1.ObjectMeta{Name: "node-1", Labels: map[string]string{hostnameLabel: "node-1"}}},
	}
	oldConfig := v1beta1.FRRConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: "cfg", Namespace: TestNamespace},
		Spec: v1beta1.FRRConfigurationSpec{
			NodeSelector: metav1.LabelSelector{MatchLabels: map[string]string{hostnameLabel: "node-0"}},
		},
	}
	updated := oldConfig.DeepCopy()
	updated.Spec.NodeSelector = metav1.LabelSelector{MatchLabels: map[string]string{hostnameLabel: "node-1"}}
	other := v1beta1.FRRConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: "other", Namespace: TestNamespace},
		Spec: v1beta1.FRRConfigurationSpec{
			NodeSelector: metav1.LabelSelector{MatchLabels: map[string]string{hostnameLabel: "node-0"}},
		},
	}

	indexer := newHostnameIndexer(t, []v1beta1.FRRConfiguration{oldConfig, other})
	full := groupWithFullList(t, updated, &oldConfig, nodes, []v1beta1.FRRConfiguration{oldConfig, other})
	indexed := groupWithHostnameIndex(t, indexer, updated, &oldConfig, nodes)
	if diff := cmp.Diff(full, indexed); diff != "" {
		t.Fatalf("same-name update differs (-full +indexed):\n%s", diff)
	}
	if _, ok := indexed.Names["node-0"]; ok {
		t.Fatalf("old node must not be validated by the new selector: %v", indexed.Names)
	}
	if diff := cmp.Diff([]string{"cfg"}, indexed.Names["node-1"]); diff != "" {
		t.Fatalf("old and new config must not be validated together (-want +got):\n%s", diff)
	}

	if err := indexer.Delete(&oldConfig); err != nil {
		t.Fatalf("deleting from indexer: %v", err)
	}
	full = groupWithFullList(t, updated, nil, nodes, []v1beta1.FRRConfiguration{other})
	indexed = groupWithHostnameIndex(t, indexer, updated, nil, nodes)
	if diff := cmp.Diff(full, indexed); diff != "" {
		t.Fatalf("deleted config must leave candidate sets (-full +indexed):\n%s", diff)
	}
	if diff := cmp.Diff([]string{"cfg"}, indexed.Names["node-1"]); diff != "" {
		t.Fatalf("deleted config must not appear in candidates (-want +got):\n%s", diff)
	}

	if warnings, err := validateConfigDelete(&oldConfig); err != nil || len(warnings) != 0 {
		t.Fatalf("delete admission must remain a no-op allow, warnings=%v err=%v", warnings, err)
	}
}

func TestHostnameIndexRawConfig(t *testing.T) {
	nodes := []corev1.Node{
		{ObjectMeta: metav1.ObjectMeta{Name: "node-0", Labels: map[string]string{hostnameLabel: "node-0"}}},
		{ObjectMeta: metav1.ObjectMeta{Name: "node-1", Labels: map[string]string{hostnameLabel: "node-1"}}},
	}
	configs := []v1beta1.FRRConfiguration{
		{
			ObjectMeta: metav1.ObjectMeta{Name: "raw-a", Namespace: TestNamespace},
			Spec: v1beta1.FRRConfigurationSpec{
				NodeSelector: metav1.LabelSelector{MatchLabels: map[string]string{hostnameLabel: "node-0"}},
				Raw:          v1beta1.RawConfig{Priority: 10, Config: "router bgp 65100\n"},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "raw-b", Namespace: TestNamespace},
			Spec: v1beta1.FRRConfigurationSpec{
				NodeSelector: metav1.LabelSelector{MatchLabels: map[string]string{hostnameLabel: "node-1"}},
				Raw:          v1beta1.RawConfig{Priority: 5, Config: "router bgp 65101\n"},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "raw-generic", Namespace: TestNamespace},
			Spec: v1beta1.FRRConfigurationSpec{
				Raw: v1beta1.RawConfig{Priority: 1, Config: "router bgp 65102\n"},
			},
		},
	}
	incoming := v1beta1.FRRConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: "incoming", Namespace: TestNamespace},
		Spec:       v1beta1.FRRConfigurationSpec{},
	}
	indexer := newHostnameIndexer(t, configs)
	full := groupWithFullList(t, &incoming, nil, nodes, configs)
	indexed := groupWithHostnameIndex(t, indexer, &incoming, nil, nodes)
	if diff := cmp.Diff(full, indexed); diff != "" {
		t.Fatalf("raw config grouping differs (-full +indexed):\n%s", diff)
	}
	if diff := cmp.Diff([]string{"incoming", "raw-a", "raw-generic"}, indexed.Names["node-0"]); diff != "" {
		t.Fatalf("node-0 raw configs differ (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff([]string{"incoming", "raw-b", "raw-generic"}, indexed.Names["node-1"]); diff != "" {
		t.Fatalf("node-1 raw configs differ (-want +got):\n%s", diff)
	}
	for node, names := range indexed.Names {
		for _, name := range names {
			if node == "node-0" && name == "raw-b" || node == "node-1" && name == "raw-a" {
				t.Fatalf("raw config %s leaked into %s", name, node)
			}
		}
	}
}

func TestHostnameIndexSecretEquivalence(t *testing.T) {
	nodes := []corev1.Node{
		{ObjectMeta: metav1.ObjectMeta{Name: "node-0", Labels: map[string]string{hostnameLabel: "node-0"}}},
		{ObjectMeta: metav1.ObjectMeta{Name: "node-1", Labels: map[string]string{hostnameLabel: "node-1"}}},
	}
	secret := v1beta1.FRRConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: "secret", Namespace: TestNamespace},
		Spec: v1beta1.FRRConfigurationSpec{
			NodeSelector: metav1.LabelSelector{MatchLabels: map[string]string{hostnameLabel: "node-0"}},
			BGP: v1beta1.BGPConfig{Routers: []v1beta1.Router{{
				ASN: 65001,
				Neighbors: []v1beta1.Neighbor{{
					ASN: 65002, Address: "192.168.111.1",
					PasswordSecret: v1beta1.SecretReference{Name: "my-secret", Namespace: TestNamespace},
				}},
			}}},
		},
	}
	inline := v1beta1.FRRConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: "inline", Namespace: TestNamespace},
		Spec: v1beta1.FRRConfigurationSpec{
			NodeSelector: metav1.LabelSelector{MatchLabels: map[string]string{hostnameLabel: "node-1"}},
			BGP: v1beta1.BGPConfig{Routers: []v1beta1.Router{{
				ASN:       65001,
				Neighbors: []v1beta1.Neighbor{{ASN: 65002, Address: "192.168.111.1", Password: "password"}},
			}}},
		},
	}
	incoming := v1beta1.FRRConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: "incoming", Namespace: TestNamespace},
		Spec:       v1beta1.FRRConfigurationSpec{},
	}
	configs := []v1beta1.FRRConfiguration{secret, inline}
	indexer := newHostnameIndexer(t, configs)

	existing := (&v1beta1.FRRConfigurationList{Items: configs}).DeepCopy()
	beforeExisting := existing.DeepCopy()
	beforeIncoming := incoming.DeepCopy()
	full := groupWithFullList(t, &incoming, nil, nodes, existing.Items)
	indexed := groupWithHostnameIndex(t, indexer, &incoming, nil, nodes)
	if diff := cmp.Diff(full, indexed); diff != "" {
		t.Fatalf("secret/inline grouping differs (-full +indexed):\n%s", diff)
	}
	if diff := cmp.Diff([]string{"incoming", "secret"}, indexed.Names["node-0"]); diff != "" {
		t.Fatalf("secret config must stay on node-0 (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff([]string{"incoming", "inline"}, indexed.Names["node-1"]); diff != "" {
		t.Fatalf("inline config must stay on node-1 (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff(beforeExisting, existing); diff != "" {
		t.Fatalf("admission mutated cached configs (-before +after):\n%s", diff)
	}
	if diff := cmp.Diff(beforeIncoming, &incoming); diff != "" {
		t.Fatalf("admission mutated the incoming config (-before +after):\n%s", diff)
	}
}

func TestHostnameIndexInformerLag(t *testing.T) {
	previousIndexer := hostnameIndexer
	t.Cleanup(func() { hostnameIndexer = previousIndexer })

	informer := toolscache.NewSharedIndexInformer(
		&toolscache.ListWatch{},
		&v1beta1.FRRConfiguration{},
		0,
		toolscache.Indexers{},
	)
	stale := v1beta1.FRRConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: "stale", Namespace: TestNamespace},
		Spec: v1beta1.FRRConfigurationSpec{
			NodeSelector: metav1.LabelSelector{MatchLabels: map[string]string{hostnameLabel: "node-0"}},
		},
	}
	if err := informer.GetStore().Add(&stale); err != nil {
		t.Fatalf("pre-populating informer store: %v", err)
	}
	if err := registerHostnameIndex(informer); err != nil {
		t.Fatalf("registering hostname index: %v", err)
	}
	if hostnameIndexer == nil {
		t.Fatal("registration did not publish the hostname indexer")
	}

	nodes := []corev1.Node{
		{ObjectMeta: metav1.ObjectMeta{Name: "node-0", Labels: map[string]string{hostnameLabel: "node-0"}}},
		{ObjectMeta: metav1.ObjectMeta{Name: "node-1", Labels: map[string]string{hostnameLabel: "node-1"}}},
	}
	incoming := v1beta1.FRRConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: "incoming", Namespace: TestNamespace},
		Spec: v1beta1.FRRConfigurationSpec{
			NodeSelector: metav1.LabelSelector{MatchLabels: map[string]string{hostnameLabel: "node-0"}},
		},
	}

	fullFromStore := func() []v1beta1.FRRConfiguration {
		objects := informer.GetStore().List()
		configs := make([]v1beta1.FRRConfiguration, 0, len(objects))
		for _, obj := range objects {
			configs = append(configs, *(obj.(*v1beta1.FRRConfiguration)).DeepCopy())
		}
		return configs
	}
	compare := func(step string) {
		t.Helper()
		configs := fullFromStore()
		full := groupWithFullList(t, &incoming, nil, nodes, configs)
		indexed := groupWithHostnameIndex(t, hostnameIndexer, &incoming, nil, nodes)
		if diff := cmp.Diff(full, indexed); diff != "" {
			t.Fatalf("%s: indexed path differs from the same informer snapshot (-full +indexed):\n%s", step, diff)
		}
	}
	compare("pre-populated objects")

	added := v1beta1.FRRConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: "added", Namespace: TestNamespace},
		Spec: v1beta1.FRRConfigurationSpec{
			NodeSelector: metav1.LabelSelector{MatchLabels: map[string]string{hostnameLabel: "node-1"}},
		},
	}
	if err := informer.GetStore().Add(&added); err != nil {
		t.Fatalf("adding after registration: %v", err)
	}
	compare("add after registration")

	moved := added.DeepCopy()
	moved.Spec.NodeSelector = metav1.LabelSelector{MatchLabels: map[string]string{hostnameLabel: "node-0"}}
	if err := informer.GetStore().Update(moved); err != nil {
		t.Fatalf("updating after registration: %v", err)
	}
	compare("update after registration")

	if err := informer.GetStore().Delete(&stale); err != nil {
		t.Fatalf("deleting after registration: %v", err)
	}
	compare("delete after registration")

	// The index must not claim to repair a stale snapshot: an object missing
	// from the informer is missing from both paths.
	missing := v1beta1.FRRConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: "missing", Namespace: TestNamespace},
		Spec: v1beta1.FRRConfigurationSpec{
			NodeSelector: metav1.LabelSelector{MatchLabels: map[string]string{hostnameLabel: "node-0"}},
		},
	}
	configs := fullFromStore()
	full := groupWithFullList(t, &incoming, nil, nodes, configs)
	indexed := groupWithHostnameIndex(t, hostnameIndexer, &incoming, nil, nodes)
	if diff := cmp.Diff(full.Names, indexed.Names); diff != "" {
		t.Fatalf("stale snapshot decisions must match (-full +indexed):\n%s", diff)
	}
	if _, ok := indexed.Names["node-0"]; !ok {
		t.Fatalf("indexed path must only see the informer snapshot: %v", indexed.Names)
	}
	for _, name := range indexed.Names["node-0"] {
		if name == missing.Name {
			t.Fatalf("indexed path saw an object absent from the informer: %v", indexed.Names)
		}
	}
}

func TestHostnameIndexLookupFailure(t *testing.T) {
	previousIndexer := hostnameIndexer
	previousNodes := getNodes
	previousLogger := Logger
	t.Cleanup(func() {
		hostnameIndexer = previousIndexer
		getNodes = previousNodes
		Logger = previousLogger
	})
	Logger = log.NewNopLogger()
	getNodes = func() ([]corev1.Node, error) {
		return []corev1.Node{{ObjectMeta: metav1.ObjectMeta{
			Name: "node-0", Labels: map[string]string{hostnameLabel: "node-0"},
		}}}, nil
	}
	// A non-nil indexer without the hostname index simulates a registration or
	// lookup failure. It must be retryable, not a false allow or a 400 denial.
	hostnameIndexer = toolscache.NewIndexer(toolscache.MetaNamespaceKeyFunc, toolscache.Indexers{})

	config := v1beta1.FRRConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: "cfg", Namespace: TestNamespace},
		Spec: v1beta1.FRRConfigurationSpec{
			NodeSelector: metav1.LabelSelector{MatchLabels: map[string]string{hostnameLabel: "node-0"}},
		},
	}
	if _, err := validateConfig(&config); !errors.Is(err, errValidationInputs) {
		t.Fatalf("expected errValidationInputs, got %v", err)
	}

	scheme := runtime.NewScheme()
	if err := v1beta1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(config)
	if err != nil {
		t.Fatal(err)
	}
	validator := FRRConfigValidator{decoder: admission.NewDecoder(scheme)}
	response := validator.Handle(t.Context(), admission.Request{AdmissionRequest: v1admission.AdmissionRequest{
		Operation: v1admission.Create,
		Object:    runtime.RawExtension{Raw: data},
	}})
	if response.Allowed || response.Result == nil || response.Result.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected a retryable 503 admission failure, got %+v", response)
	}

	if err := registerHostnameIndex(nil); err == nil {
		t.Fatal("expected a type-assertion error for a nil informer")
	}
}

func TestHostnameIndexPathSelection(t *testing.T) {
	previousIndexer := hostnameIndexer
	previousConfigs := getFRRConfigurations
	previousIndexed := getIndexedFRRConfigurations
	previousNodes := getNodes
	t.Cleanup(func() {
		hostnameIndexer = previousIndexer
		getFRRConfigurations = previousConfigs
		getIndexedFRRConfigurations = previousIndexed
		getNodes = previousNodes
	})
	getNodes = func() ([]corev1.Node, error) { return nil, nil }

	fullCalled := false
	getFRRConfigurations = func() (*v1beta1.FRRConfigurationList, error) {
		fullCalled = true
		return &v1beta1.FRRConfigurationList{}, nil
	}
	indexedCalled := false
	getIndexedFRRConfigurations = func([]nodeAndConfigs) (*v1beta1.FRRConfigurationList, error) {
		indexedCalled = true
		return &v1beta1.FRRConfigurationList{}, nil
	}
	config := &v1beta1.FRRConfiguration{}

	hostnameIndexer = nil
	if _, err := validateConfig(config); err != nil {
		t.Fatalf("full-list validation failed: %v", err)
	}
	if !fullCalled || indexedCalled {
		t.Fatalf("disabled index must use the full list: full=%t indexed=%t", fullCalled, indexedCalled)
	}

	hostnameIndexer = toolscache.NewIndexer(toolscache.MetaNamespaceKeyFunc, toolscache.Indexers{})
	fullCalled, indexedCalled = false, false
	if _, err := validateConfig(config); err != nil {
		t.Fatalf("indexed validation failed: %v", err)
	}
	if fullCalled || !indexedCalled {
		t.Fatalf("enabled path must use the index: full=%t indexed=%t", fullCalled, indexedCalled)
	}
}

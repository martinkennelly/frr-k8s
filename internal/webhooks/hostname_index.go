// SPDX-License-Identifier:Apache-2.0

package webhooks

import (
	"fmt"

	"github.com/metallb/frr-k8s/api/v1beta1"
	toolscache "k8s.io/client-go/tools/cache"
	"sigs.k8s.io/controller-runtime/pkg/cache"
)

const (
	// hostnameIndexName is the name of the FRRConfiguration informer index
	// that buckets configurations by their exact hostname MatchLabel.
	hostnameIndexName = "webhook-hostname"
	hostnameLabel     = "kubernetes.io/hostname"
	genericBucket     = "generic"
)

// hostnameIndexLookup is a synthetic lookup object. Passing it to Index makes
// client-go resolve the union of all keys under one store RLock, so a config
// moving between the generic and a hostname bucket cannot be missed between
// separate ByIndex calls.
type hostnameIndexLookup []string

func hostnameBucket(hostname string) string {
	return "host:" + hostname
}

// hostnameIndexFunc maps a configuration to the generic bucket when it has no
// exact kubernetes.io/hostname MatchLabel, or to that hostname's bucket
// otherwise. Configurations using MatchExpressions, including hostname
// expressions, stay in the generic bucket and are still checked by the full
// selector fan-out.
func hostnameIndexFunc(obj any) ([]string, error) {
	switch obj := obj.(type) {
	case hostnameIndexLookup:
		return []string(obj), nil
	case *v1beta1.FRRConfiguration:
		if hostname, ok := obj.Spec.NodeSelector.MatchLabels[hostnameLabel]; ok {
			return []string{hostnameBucket(hostname)}, nil
		}
		return []string{genericBucket}, nil
	default:
		return nil, fmt.Errorf("hostname index: expected FRRConfiguration, got %T", obj)
	}
}

// hostnameIndexer is non-nil only when the hostname index is enabled and
// successfully registered on the existing FRRConfiguration informer.
var hostnameIndexer toolscache.Indexer

// registerHostnameIndex type-asserts the controller-runtime informer to the
// underlying client-go shared index informer and installs the hostname index.
func registerHostnameIndex(informer cache.Informer) error {
	shared, ok := informer.(toolscache.SharedIndexInformer)
	if !ok {
		return fmt.Errorf("hostname index: informer is %T, not a SharedIndexInformer", informer)
	}
	return addHostnameIndex(shared)
}

func addHostnameIndex(informer toolscache.SharedIndexInformer) error {
	if err := informer.AddIndexers(toolscache.Indexers{hostnameIndexName: hostnameIndexFunc}); err != nil {
		return fmt.Errorf("hostname index: adding indexers: %w", err)
	}
	hostnameIndexer = informer.GetIndexer()
	return nil
}

// getCandidateConfigurations returns the union of generic configurations and
// configurations whose hostname bucket matches a selected node. The result is
// a superset of the configurations that can match those nodes; the existing
// full-selector fan-out remains the semantic authority.
func getCandidateConfigurations(indexer toolscache.Indexer, matchingNodes []nodeAndConfigs) (*v1beta1.FRRConfigurationList, error) {
	keys := make(hostnameIndexLookup, 0, len(matchingNodes)+1)
	keys = append(keys, genericBucket)
	for _, node := range matchingNodes {
		keys = append(keys, hostnameBucket(node.labels[hostnameLabel]))
	}

	objects, err := indexer.Index(hostnameIndexName, keys)
	if err != nil {
		return nil, err
	}

	configs := &v1beta1.FRRConfigurationList{Items: make([]v1beta1.FRRConfiguration, 0, len(objects))}
	seen := make(map[string]struct{}, len(objects))
	for _, obj := range objects {
		cfg, ok := obj.(*v1beta1.FRRConfiguration)
		if !ok {
			return nil, fmt.Errorf("hostname index: expected FRRConfiguration, got %T", obj)
		}
		key := cfg.Namespace + "/" + cfg.Name
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		configs.Items = append(configs.Items, *cfg)
	}
	return configs, nil
}

var getIndexedFRRConfigurations = func(matchingNodes []nodeAndConfigs) (*v1beta1.FRRConfigurationList, error) {
	if hostnameIndexer == nil {
		return nil, fmt.Errorf("hostname index is not registered")
	}
	return getCandidateConfigurations(hostnameIndexer, matchingNodes)
}

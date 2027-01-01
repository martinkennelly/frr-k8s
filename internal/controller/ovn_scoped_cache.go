// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"crypto/sha256"
	"encoding/base32"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"sync"

	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"

	frrk8sv1beta1 "github.com/metallb/frr-k8s/api/v1beta1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// OVNRouteAdvertisementsNodeLabel is the label OVN sets on generated
	// per-node FRRConfigurations. Its value is the encoded node name.
	OVNRouteAdvertisementsNodeLabel = "k8s.ovn.org/route-advertisements-node"
	kubernetesHostnameLabel         = "kubernetes.io/hostname"
)

// Hostname uniqueness precondition
//
// The two-cache split requires kubernetes.io/hostname values to be unique
// across nodes; duplicate hostname labels are unsupported user error. OVN
// per-node FRRConfigurations are labeled with their node name and pin that
// node's hostname, so with unique hostnames a configuration labeled for
// another node can never match this node and is safe to exclude from the
// primary and fallback caches.
//
// If two nodes nevertheless share a hostname, the legacy namespace-wide
// list would select both nodes' per-node configurations on both nodes,
// while the two-cache view deliberately keeps own-label-only selection:
// this node's labeled configurations plus unlabeled configurations. The
// split does not attempt collision detection or fallback; the hostname
// uniqueness precondition is the supported way to avoid that consequence.

// errConfigNotForLocalNode marks a labeled configuration whose selector no
// longer matches this node, for example after a hostname change. It is not a
// contract violation: the configuration is simply not ours to apply.
var errConfigNotForLocalNode = errors.New("configuration does not select the local node")

// routeAdvertisementsNodeLabel mirrors OVN's RouteAdvertisementsNodeLabel.
// Names longer than a label value allow are replaced by a prefixed,
// unpadded base32 SHA-256 digest. The underscore keeps hashed values distinct
// from valid DNS node names.
func RouteAdvertisementsNodeLabel(nodeName string) string {
	if len(nodeName) <= validation.LabelValueMaxLength {
		return nodeName
	}
	digest := sha256.Sum256([]byte(nodeName))
	return "node_" + base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(digest[:])
}

// primaryNodeLabelSelector selects the OVN-managed configurations generated
// for this node.
func PrimaryNodeLabelSelector(key, value string) labels.Selector {
	return labels.SelectorFromSet(labels.Set{key: value})
}

// fallbackNodeLabelSelector selects configurations that carry no OVN per-node
// label. A second cache is required because controller-runtime permits only
// one ByObject selector per GVK.
func FallbackNodeLabelSelector(key string) labels.Selector {
	requirement, err := labels.NewRequirement(key, selection.DoesNotExist, nil)
	if err != nil {
		panic(err)
	}
	return labels.NewSelector().Add(*requirement)
}

// validateOVNNodeLabelAuthority enforces the contract that makes the
// two-cache split semantics-preserving: a configuration carrying the OVN
// per-node label must be pinned by hostname to exactly the node named by the
// label. A labeled multi-node configuration would be invisible to the other
// matching nodes, so it is rejected instead of silently changing behavior.
func validateOVNNodeLabelAuthority(cfg *frrk8sv1beta1.FRRConfiguration, nodeLabels map[string]string, key, value string) error {
	if cfg.Labels[key] != value {
		return fmt.Errorf("FRRConfiguration %s/%s carries %s=%q, expected %q", cfg.Namespace, cfg.Name, key, cfg.Labels[key], value)
	}
	selector := cfg.Spec.NodeSelector
	matches, err := nodeSelectorMatches(&selector, nodeLabels)
	if err != nil {
		return fmt.Errorf("FRRConfiguration %s/%s has an invalid nodeSelector: %w", cfg.Namespace, cfg.Name, err)
	}
	if !matches {
		return errConfigNotForLocalNode
	}
	if len(selector.MatchExpressions) != 0 {
		return fmt.Errorf("FRRConfiguration %s/%s carries %s but uses matchExpressions; per-node configurations must pin %s", cfg.Namespace, cfg.Name, key, kubernetesHostnameLabel)
	}
	hostname, hasHostname := nodeLabels[kubernetesHostnameLabel]
	if !hasHostname {
		return fmt.Errorf("local node has no %s label required by FRRConfiguration %s/%s", kubernetesHostnameLabel, cfg.Namespace, cfg.Name)
	}
	if selector.MatchLabels[kubernetesHostnameLabel] != hostname {
		return fmt.Errorf("FRRConfiguration %s/%s carries %s=%q but does not pin %s=%q", cfg.Namespace, cfg.Name, key, value, kubernetesHostnameLabel, hostname)
	}
	for name, want := range selector.MatchLabels {
		if got := nodeLabels[name]; got != want {
			return fmt.Errorf("FRRConfiguration %s/%s selector %s=%q does not match local node value %q", cfg.Namespace, cfg.Name, name, want, got)
		}
	}
	return nil
}

// mergeFRRConfigurations resolves duplicates before evaluating label authority.
func mergeFRRConfigurations(primary, fallback []frrk8sv1beta1.FRRConfiguration, nodeLabels map[string]string, key, value string,
	getCurrent func(types.NamespacedName) (*frrk8sv1beta1.FRRConfiguration, error),
) ([]frrk8sv1beta1.FRRConfiguration, error) {
	merged := make(map[types.NamespacedName]frrk8sv1beta1.FRRConfiguration, len(primary)+len(fallback))
	for _, cfg := range fallback {
		merged[client.ObjectKeyFromObject(&cfg)] = cfg
	}
	for _, cfg := range primary {
		name := client.ObjectKeyFromObject(&cfg)
		if previous, found := merged[name]; found {
			preferred := newerFRRConfiguration(&previous, &cfg, key)
			if preferred == nil {
				if getCurrent == nil {
					return nil, fmt.Errorf("conflicting cached FRRConfiguration %s requires an authoritative read", name)
				}
				var err error
				preferred, err = getCurrent(name)
				if k8serrors.IsNotFound(err) {
					delete(merged, name)
					continue
				}
				if err != nil {
					return nil, fmt.Errorf("reading current FRRConfiguration %s: %w", name, err)
				}
			}
			cfg = *preferred
		}
		merged[name] = cfg
	}

	names := make([]types.NamespacedName, 0, len(merged))
	for name := range merged {
		names = append(names, name)
	}
	sort.Slice(names, func(i, j int) bool {
		if names[i].Namespace == names[j].Namespace {
			return names[i].Name < names[j].Name
		}
		return names[i].Namespace < names[j].Namespace
	})

	result := make([]frrk8sv1beta1.FRRConfiguration, 0, len(names))
	for _, name := range names {
		cfg := merged[name]
		if labelValue, hasLabel := cfg.Labels[key]; hasLabel {
			if labelValue != value {
				continue
			}
			if err := validateOVNNodeLabelAuthority(&cfg, nodeLabels, key, value); err != nil {
				if errors.Is(err, errConfigNotForLocalNode) {
					continue
				}
				frrConfigLabelContractViolations.Inc()
				return nil, err
			}
		}
		result = append(result, cfg)
	}
	return result, nil
}

// newerFRRConfiguration returns nil when the two watches do not establish
// the current object. Resource versions are opaque and cannot break ties.
func newerFRRConfiguration(a, b *frrk8sv1beta1.FRRConfiguration, labelKey string) *frrk8sv1beta1.FRRConfiguration {
	if a.UID != b.UID {
		if a.CreationTimestamp.After(b.CreationTimestamp.Time) {
			return a
		}
		if b.CreationTimestamp.After(a.CreationTimestamp.Time) {
			return b
		}
		return nil
	}
	if a.Generation > b.Generation {
		return a
	}
	if b.Generation > a.Generation {
		return b
	}
	aLabel, aLabeled := a.Labels[labelKey]
	bLabel, bLabeled := b.Labels[labelKey]
	if aLabeled == bLabeled && aLabel == bLabel && apiequality.Semantic.DeepEqual(a.Spec, b.Spec) {
		return b
	}
	return nil
}

// configListBytes estimates the serialized size of a configuration list for
// the initial-list metric. It is only called once per source.
func configListBytes(configs []frrk8sv1beta1.FRRConfiguration) int {
	total := 0
	for i := range configs {
		encoded, err := json.Marshal(configs[i])
		if err != nil {
			continue
		}
		total += len(encoded)
	}
	return total
}

// listConfigs returns the configurations this daemon must consider. With the
// prototype disabled it is the historical single namespace-wide cache list.
// With it enabled, the manager cache holds only this node's labeled configs
// and the fallback cache holds unlabeled configs; the two are merged before
// configsForNode applies selector semantics.
func (r *FRRConfigurationReconciler) listConfigs(ctx context.Context) ([]frrk8sv1beta1.FRRConfiguration, error) {
	primary := frrk8sv1beta1.FRRConfigurationList{}
	if err := r.List(ctx, &primary, client.UnsafeDisableDeepCopy); err != nil {
		return nil, err
	}
	r.recordSourceMetrics("primary", primary.Items, &r.primaryListOnce)

	if !r.OVNScopedCacheEnabled {
		return primary.Items, nil
	}
	if r.FallbackReader == nil {
		return nil, fmt.Errorf("OVN-scoped FRRConfiguration cache is enabled without a fallback reader")
	}

	fallback := frrk8sv1beta1.FRRConfigurationList{}
	if err := r.FallbackReader.List(ctx, &fallback, client.InNamespace(r.Namespace), client.UnsafeDisableDeepCopy); err != nil {
		return nil, err
	}
	r.recordSourceMetrics("fallback", fallback.Items, &r.fallbackListOnce)

	if len(primary.Items)+len(fallback.Items) == 0 {
		return nil, nil
	}

	node := &corev1.Node{}
	if err := r.Get(ctx, types.NamespacedName{Name: r.NodeName}, node); err != nil {
		return nil, err
	}
	return mergeFRRConfigurations(primary.Items, fallback.Items, node.Labels, r.NodeLabelKey, r.NodeLabelValue,
		func(name types.NamespacedName) (*frrk8sv1beta1.FRRConfiguration, error) {
			if r.APIReader == nil {
				return nil, fmt.Errorf("OVN-scoped FRRConfiguration cache is enabled without an API reader")
			}
			var current frrk8sv1beta1.FRRConfiguration
			err := r.APIReader.Get(ctx, name, &current)
			return &current, err
		})
}

func (r *FRRConfigurationReconciler) recordSourceMetrics(source string, configs []frrk8sv1beta1.FRRConfiguration, once *sync.Once) {
	frrConfigCacheObjects.WithLabelValues(source).Set(float64(len(configs)))
	once.Do(func() {
		frrConfigInitialListObjects.WithLabelValues(source).Set(float64(len(configs)))
		frrConfigInitialListBytes.WithLabelValues(source).Set(float64(configListBytes(configs)))
	})
}

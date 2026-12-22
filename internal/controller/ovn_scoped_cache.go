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

// mergeFRRConfigurations unions the primary (node-labeled) and fallback
// (unlabeled) cache contents before configsForNode applies the authoritative
// selector semantics. Configurations labeled for another node are excluded,
// and duplicates observed in both caches during a label transition are
// collapsed by namespace/name.
func mergeFRRConfigurations(primary, fallback []frrk8sv1beta1.FRRConfiguration, nodeLabels map[string]string, key, value string) ([]frrk8sv1beta1.FRRConfiguration, error) {
	merged := make(map[string]frrk8sv1beta1.FRRConfiguration, len(primary)+len(fallback))
	add := func(cfg frrk8sv1beta1.FRRConfiguration, fromPrimary bool) error {
		if labelValue, hasLabel := cfg.Labels[key]; hasLabel {
			if labelValue != value {
				return nil
			}
			if err := validateOVNNodeLabelAuthority(&cfg, nodeLabels, key, value); err != nil {
				if errors.Is(err, errConfigNotForLocalNode) {
					return nil
				}
				return err
			}
		}
		mapKey := cfg.Namespace + "/" + cfg.Name
		existing, found := merged[mapKey]
		if !found {
			merged[mapKey] = cfg
			return nil
		}
		merged[mapKey] = preferFRRConfiguration(existing, cfg, fromPrimary)
		return nil
	}

	for _, cfg := range fallback {
		if err := add(cfg, false); err != nil {
			return nil, err
		}
	}
	for _, cfg := range primary {
		if err := add(cfg, true); err != nil {
			return nil, err
		}
	}

	names := make([]string, 0, len(merged))
	for name := range merged {
		names = append(names, name)
	}
	sort.Strings(names)

	result := make([]frrk8sv1beta1.FRRConfiguration, 0, len(names))
	for _, name := range names {
		result = append(result, merged[name])
	}
	return result, nil
}

// preferFRRConfiguration resolves the two cache views of one object. The
// primary cache is authoritative for the same UID because it carries the
// current OVN label. A recreated object (different UID) is resolved by
// creation time so a stale cache cannot resurrect the old configuration.
func preferFRRConfiguration(existing, incoming frrk8sv1beta1.FRRConfiguration, incomingPrimary bool) frrk8sv1beta1.FRRConfiguration {
	if existing.UID == incoming.UID {
		if incomingPrimary {
			return incoming
		}
		return existing
	}
	if incoming.CreationTimestamp.After(existing.CreationTimestamp.Time) {
		return incoming
	}
	if existing.CreationTimestamp.After(incoming.CreationTimestamp.Time) {
		return existing
	}
	if incomingPrimary {
		return incoming
	}
	return existing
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
	merged, err := mergeFRRConfigurations(primary.Items, fallback.Items, node.Labels, r.NodeLabelKey, r.NodeLabelValue)
	if err != nil {
		frrConfigLabelContractViolations.Inc()
		return nil, err
	}
	return merged, nil
}

func (r *FRRConfigurationReconciler) recordSourceMetrics(source string, configs []frrk8sv1beta1.FRRConfiguration, once *sync.Once) {
	frrConfigCacheObjects.WithLabelValues(source).Set(float64(len(configs)))
	once.Do(func() {
		frrConfigInitialListObjects.WithLabelValues(source).Set(float64(len(configs)))
		frrConfigInitialListBytes.WithLabelValues(source).Set(float64(configListBytes(configs)))
	})
}

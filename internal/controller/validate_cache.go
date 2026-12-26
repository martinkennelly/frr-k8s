// SPDX-License-Identifier:Apache-2.0

package controller

import (
	"sync"

	v1beta1 "github.com/metallb/frr-k8s/api/v1beta1"
	"github.com/metallb/frr-k8s/internal/frr"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/lru"
)

// conversionCacheKey identifies one immutable revision of an
// FRRConfiguration. Generation changes on every spec update and UID changes
// when a resource is deleted and recreated with the same name.
type conversionCacheKey struct {
	uid        string
	generation int64
}

// convertedConfig is the per-configuration part of apiToFRR. It is immutable
// after publication in the cache. Routers are cloned before the cross-config
// merge because merging mutates its inputs.
type convertedConfig struct {
	raw         *namedRawConfig
	bfdProfiles []*frr.BFDProfile
	routers     []*frr.RouterConfig
	err         error
}

// conversionCacheSize bounds the per-generation conversion cache. A 750-CUDN
// B-011-shaped population is about 52k configurations, so this holds the full
// working set while capping memory for larger clusters.
const conversionCacheSize = 100000

type conversionCache struct {
	sync.Mutex
	entries *lru.Cache
	// convertFn is overridable in tests to count conversions.
	convertFn func(v1beta1.FRRConfiguration, []frr.IncomingFilter, map[string]corev1.Secret) *convertedConfig
}

func newConversionCache(size int) *conversionCache {
	return &conversionCache{entries: lru.New(size)}
}

func (c *conversionCache) convert(cfg v1beta1.FRRConfiguration, alwaysBlock []frr.IncomingFilter, secrets map[string]corev1.Secret) *convertedConfig {
	if c != nil && c.convertFn != nil {
		return c.convertFn(cfg, alwaysBlock, secrets)
	}
	return convertConfig(cfg, alwaysBlock, secrets)
}

var validationConversionCache = newConversionCache(conversionCacheSize)

func conversionCacheEligible(cfg v1beta1.FRRConfiguration) bool {
	if cfg.UID == "" || cfg.Generation == 0 {
		return false
	}
	for _, r := range cfg.Spec.BGP.Routers {
		for _, n := range r.Neighbors {
			if n.PasswordSecret.Name != "" {
				// resetSecrets resolves secret-only neighbor passwords
				// across configurations, so this conversion is not a
				// function of the configuration alone.
				return false
			}
		}
	}
	return true
}

func cachedConversion(cfg v1beta1.FRRConfiguration, alwaysBlock []frr.IncomingFilter, secrets map[string]corev1.Secret, cache *conversionCache, admissionCandidate bool) *convertedConfig {
	if admissionCandidate || cache == nil || !conversionCacheEligible(cfg) {
		return cache.convert(cfg, alwaysBlock, secrets)
	}
	key := conversionCacheKey{uid: string(cfg.UID), generation: cfg.Generation}

	cache.Lock()
	cached, ok := cache.entries.Get(key)
	cache.Unlock()
	if ok {
		return cloneConvertedConfig(cached.(*convertedConfig))
	}

	converted := cache.convert(cfg, alwaysBlock, secrets)
	cache.Lock()
	cache.entries.Add(key, cloneConvertedConfig(converted))
	cache.Unlock()
	return converted
}

func cloneConvertedConfig(in *convertedConfig) *convertedConfig {
	out := &convertedConfig{
		raw:         in.raw,
		bfdProfiles: in.bfdProfiles,
		err:         in.err,
	}
	if in.routers != nil {
		out.routers = make([]*frr.RouterConfig, len(in.routers))
		for i, r := range in.routers {
			out.routers[i] = cloneRouterConfig(r)
		}
	}
	return out
}

func cloneRouterConfig(in *frr.RouterConfig) *frr.RouterConfig {
	out := *in
	out.IPV4Prefixes = cloneSlice(in.IPV4Prefixes)
	out.IPV6Prefixes = cloneSlice(in.IPV6Prefixes)
	out.ImportVRFs = cloneSlice(in.ImportVRFs)
	out.Neighbors = make([]*frr.NeighborConfig, len(in.Neighbors))
	for i, n := range in.Neighbors {
		out.Neighbors[i] = cloneNeighborConfig(n)
	}
	out.EVPN = cloneEVPNConfig(in.EVPN)
	return &out
}

func cloneNeighborConfig(in *frr.NeighborConfig) *frr.NeighborConfig {
	out := *in
	out.Port = clonePtr(in.Port)
	out.HoldTime = clonePtr(in.HoldTime)
	out.KeepaliveTime = clonePtr(in.KeepaliveTime)
	out.ConnectTime = clonePtr(in.ConnectTime)
	out.AlwaysBlock = cloneSlice(in.AlwaysBlock)
	out.AddressFamilies = cloneSlice(in.AddressFamilies)
	out.Incoming = frr.AllowedIn{
		All:        in.Incoming.All,
		PrefixesV4: cloneSlice(in.Incoming.PrefixesV4),
		PrefixesV6: cloneSlice(in.Incoming.PrefixesV6),
	}
	out.Outgoing = frr.AllowedOut{
		PrefixesV4:                     cloneSlice(in.Outgoing.PrefixesV4),
		PrefixesV6:                     cloneSlice(in.Outgoing.PrefixesV6),
		NextHopV4:                      in.Outgoing.NextHopV4,
		NextHopV6:                      in.Outgoing.NextHopV6,
		LocalPrefPrefixesModifiers:     cloneSlice(in.Outgoing.LocalPrefPrefixesModifiers),
		CommunityPrefixesModifiers:     cloneSlice(in.Outgoing.CommunityPrefixesModifiers),
		AsPathPrependPrefixesModifiers: cloneSlice(in.Outgoing.AsPathPrependPrefixesModifiers),
	}
	return &out
}

func cloneEVPNConfig(in *frr.EVPNConfig) *frr.EVPNConfig {
	if in == nil {
		return nil
	}
	out := *in
	out.AdvertiseVNIs = clonePtr(in.AdvertiseVNIs)
	out.L2VNIs = cloneSlice(in.L2VNIs)
	for i := range out.L2VNIs {
		out.L2VNIs[i].ImportRTs = cloneSlice(in.L2VNIs[i].ImportRTs)
		out.L2VNIs[i].ExportRTs = cloneSlice(in.L2VNIs[i].ExportRTs)
	}
	if in.L3VNI != nil {
		l3 := *in.L3VNI
		l3.ImportRTs = cloneSlice(in.L3VNI.ImportRTs)
		l3.ExportRTs = cloneSlice(in.L3VNI.ExportRTs)
		l3.AdvertisePrefixes = cloneSlice(in.L3VNI.AdvertisePrefixes)
		out.L3VNI = &l3
	}
	return &out
}

func clonePtr[T any](in *T) *T {
	if in == nil {
		return nil
	}
	out := *in
	return &out
}

// cloneSlice returns an exact-length copy so append cannot write into the
// cached backing array.
func cloneSlice[T any](in []T) []T {
	if in == nil {
		return nil
	}
	out := make([]T, len(in))
	copy(out, in)
	return out
}

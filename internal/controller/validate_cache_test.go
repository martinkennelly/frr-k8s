// SPDX-License-Identifier:Apache-2.0

package controller

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	v1beta1 "github.com/metallb/frr-k8s/api/v1beta1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
)

func resetValidationConversionCache() {
	validationConversionCache = newConversionCache(conversionCacheSize)
}

func a049CacheTestConfig(name, uid string, generation int64) v1beta1.FRRConfiguration {
	return v1beta1.FRRConfiguration{
		ObjectMeta: metav1.ObjectMeta{
			Name:       name,
			Namespace:  "default",
			UID:        types.UID(uid),
			Generation: generation,
		},
		Spec: v1beta1.FRRConfigurationSpec{
			BGP: v1beta1.BGPConfig{
				BFDProfiles: []v1beta1.BFDProfile{{
					Name:             "bfd-profile",
					ReceiveInterval:  ptr.To[uint32](300),
					TransmitInterval: ptr.To[uint32](300),
				}},
				Routers: []v1beta1.Router{{
					ASN: 65001,
					ID:  "192.0.2.1",
					Neighbors: []v1beta1.Neighbor{{
						ASN:        65002,
						Address:    "192.0.2.2",
						BFDProfile: "bfd-profile",
					}},
					Prefixes: []string{"192.0.2.0/24"},
				}},
			},
		},
	}
}

func validateUncached(cfgs []v1beta1.FRRConfiguration) error {
	copied := deepCopyConfigs(cfgs)
	resetSecrets(copied)
	_, err := apiToFRRWithCache(ClusterResources{FRRConfigs: copied}, nil, nil)
	return err
}

// benignAdmissionCandidate is appended by validateCached so the
// configurations under test are treated as the persisted population.
// Validate bypasses the conversion cache for the last item of each list
// because it is the admission candidate.
func benignAdmissionCandidate() v1beta1.FRRConfiguration {
	return v1beta1.FRRConfiguration{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "admission-candidate",
			Namespace:  "default",
			UID:        types.UID("uid-admission-candidate"),
			Generation: 1,
		},
		Spec: v1beta1.FRRConfigurationSpec{
			BGP: v1beta1.BGPConfig{
				Routers: []v1beta1.Router{{
					ASN:       64512,
					ID:        "192.0.2.254",
					VRF:       "admission-candidate",
					Neighbors: []v1beta1.Neighbor{{ASN: 64513, Address: "192.0.2.253"}},
				}},
			},
		},
	}
}

func validateCached(cfgs []v1beta1.FRRConfiguration) error {
	withCandidate := append(deepCopyConfigs(cfgs), benignAdmissionCandidate())
	list := &v1beta1.FRRConfigurationList{Items: withCandidate}
	return Validate(list)
}

func TestValidateConversionCacheEquivalence(t *testing.T) {
	resetValidationConversionCache()

	valid := a049CacheTestConfig("valid", "uid-valid", 1)
	valid.Spec.Raw = v1beta1.RawConfig{Config: "log stdout"}

	secondRouter := a049CacheTestConfig("second", "uid-second", 1)
	secondRouter.Spec.BGP.Routers[0].VRF = "red"
	secondRouter.Spec.BGP.Routers[0].Neighbors[0].Address = "192.0.2.3"

	duplicateBFD := a049CacheTestConfig("dup-bfd", "uid-dup-bfd", 1)
	duplicateBFD.Spec.BGP.BFDProfiles = append(duplicateBFD.Spec.BGP.BFDProfiles, duplicateBFD.Spec.BGP.BFDProfiles[0])

	badPrefix := a049CacheTestConfig("bad-prefix", "uid-bad-prefix", 1)
	badPrefix.Spec.BGP.Routers[0].Prefixes = []string{"not-a-prefix"}

	badNeighbor := a049CacheTestConfig("bad-neighbor", "uid-bad-neighbor", 1)
	badNeighbor.Spec.BGP.Routers[0].Neighbors[0].Address = ""

	secretCfg := a049CacheTestConfig("secret", "uid-secret", 1)
	secretCfg.Spec.BGP.Routers[0].Neighbors[0].PasswordSecret = v1beta1.SecretReference{Name: "bgp-secret"}
	secretCfg.Spec.BGP.Routers[0].Neighbors[0].Password = ""

	peerWithPassword := a049CacheTestConfig("peer", "uid-peer", 1)
	peerWithPassword.Spec.BGP.Routers[0].Neighbors[0].Password = "resolved-password"

	tests := []struct {
		name string
		cfgs []v1beta1.FRRConfiguration
	}{
		{name: "valid", cfgs: []v1beta1.FRRConfiguration{valid}},
		{name: "merge", cfgs: []v1beta1.FRRConfiguration{valid, secondRouter}},
		{name: "duplicate BFD", cfgs: []v1beta1.FRRConfiguration{duplicateBFD}},
		{name: "bad prefix", cfgs: []v1beta1.FRRConfiguration{badPrefix}},
		{name: "bad neighbor", cfgs: []v1beta1.FRRConfiguration{badNeighbor}},
		{name: "secret resolution", cfgs: []v1beta1.FRRConfiguration{secretCfg, peerWithPassword}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			want := validateUncached(tc.cfgs)
			for i := range 2 {
				got := validateCached(tc.cfgs)
				if (got == nil) != (want == nil) || (got != nil && got.Error() != want.Error()) {
					t.Fatalf("call %d: cached error = %v, uncached error = %v", i, got, want)
				}
			}
		})
	}
}

func TestAPIFRRConversionCacheEquivalence(t *testing.T) {
	resetValidationConversionCache()

	configs := []v1beta1.FRRConfiguration{
		a049CacheTestConfig("a", "uid-a", 1),
		a049CacheTestConfig("b", "uid-b", 1),
		a049CacheTestConfig("c", "uid-c", 1),
	}
	for i := range configs {
		configs[i].Spec.BGP.Routers[0].VRF = "red"
		configs[i].Spec.BGP.Routers[0].EVPN = &v1beta1.EVPNConfig{
			AdvertiseVNIs: ptr.To(v1beta1.VNIAdvertisementAll),
			AdvertiseSVI:  true,
			L2VNIs: []v1beta1.L2VNI{{
				VNI: 100,
				VNIProperties: v1beta1.VNIProperties{
					RD:        "65001:100",
					ImportRTs: []v1beta1.ImportRouteTarget{"65001:100"},
					ExportRTs: []v1beta1.ExportRouteTarget{"65001:100"},
				},
			}},
		}
		configs[i].Spec.BGP.Routers[0].Neighbors[0].AddressFamilies = []v1beta1.AddressFamily{"unicast", "evpn"}
		configs[i].Spec.BGP.Routers[0].Neighbors[0].ToAdvertise = v1beta1.Advertise{
			Allowed: v1beta1.AllowedOutPrefixes{
				Prefixes: []string{"192.0.2.0/24"},
				Mode:     v1beta1.AllowRestricted,
			},
			NextHop: v1beta1.NextHop{IPv4: "192.0.2.1"},
			PrefixesWithAsPathPrepend: []v1beta1.AsPathPrependPrefixes{{
				Prefixes:      []string{"192.0.2.0/24"},
				AsPathPrepend: 3,
			}},
		}
	}
	// Same VRF and neighbor address forces router/neighbor/EVPN merges.
	configs[1].Spec.BGP.Routers[0].Neighbors[0].Address = "192.0.2.2"
	configs[2].Spec.BGP.Routers[0].Neighbors[0].Address = "192.0.2.3"
	configs[2].Spec.Raw = v1beta1.RawConfig{Config: "log stdout"}
	configs[2].Spec.BGP.Routers[0].Imports = []v1beta1.Import{{VRF: "blue"}}
	configs[2].Spec.BGP.Routers[0].EVPN.L3VNI = &v1beta1.L3VNI{
		VNI: 200,
		VNIProperties: v1beta1.VNIProperties{
			RD:        "65001:200",
			ImportRTs: []v1beta1.ImportRouteTarget{"65001:200"},
			ExportRTs: []v1beta1.ExportRouteTarget{"65001:200"},
		},
		AdvertisePrefixes: []v1beta1.AdvertisePrefixType{v1beta1.AdvertisePrefixUnicast},
	}
	configs[2].Spec.BGP.Routers[0].Neighbors[0].ToReceive = v1beta1.Receive{
		Allowed: v1beta1.AllowedInPrefixes{
			Prefixes: []v1beta1.PrefixSelector{{Prefix: "198.51.100.0/24", LE: 32, GE: 24}},
			Mode:     v1beta1.AllowRestricted,
		},
	}

	resources := ClusterResources{FRRConfigs: deepCopyConfigs(configs)}
	resourcesBefore := ClusterResources{FRRConfigs: deepCopyConfigs(configs)}
	want, wantErr := apiToFRR(resources, nil)
	if !reflect.DeepEqual(resources.FRRConfigs, resourcesBefore.FRRConfigs) {
		t.Fatal("apiToFRR mutated its input configurations")
	}
	for i := range 2 {
		got, gotErr := apiToFRRWithCache(ClusterResources{FRRConfigs: deepCopyConfigs(configs)}, nil, validationConversionCache)
		if (gotErr == nil) != (wantErr == nil) || (gotErr != nil && gotErr.Error() != wantErr.Error()) {
			t.Fatalf("call %d: cached error = %v, uncached error = %v", i, gotErr, wantErr)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("call %d: cached config differs from uncached config", i)
		}
	}
}

func TestValidateConversionCacheGenerationInvalidation(t *testing.T) {
	resetValidationConversionCache()

	cfg := a049CacheTestConfig("changing", "uid-changing", 1)
	cfg.Spec.BGP.Routers[0].Neighbors[0].Address = ""
	if err := validateCached([]v1beta1.FRRConfiguration{cfg}); err == nil {
		t.Fatal("expected invalid neighbor error")
	}

	cfg.Spec.BGP.Routers[0].Neighbors[0].Address = "192.0.2.2"
	cfg.Generation = 2
	if err := validateCached([]v1beta1.FRRConfiguration{cfg}); err != nil {
		t.Fatalf("expected generation 2 to invalidate cached error, got %v", err)
	}

	cfg.Spec.BGP.Routers[0].Neighbors[0].Address = ""
	cfg.Generation = 3
	if err := validateCached([]v1beta1.FRRConfiguration{cfg}); err == nil {
		t.Fatal("expected generation 3 to invalidate cached success")
	}

	// Recreating the same name with a new UID must not reuse the old entry.
	recreated := a049CacheTestConfig("changing", "uid-recreated", 1)
	if err := validateCached([]v1beta1.FRRConfiguration{recreated}); err != nil {
		t.Fatalf("expected recreated UID to use a fresh entry, got %v", err)
	}
}

func TestValidateConversionCacheSecretBypass(t *testing.T) {
	resetValidationConversionCache()

	secretCfg := a049CacheTestConfig("secret", "uid-secret-only", 1)
	secretCfg.Spec.BGP.Routers[0].Neighbors[0].PasswordSecret = v1beta1.SecretReference{Name: "bgp-secret"}
	secretCfg.Spec.BGP.Routers[0].Neighbors[0].Password = ""

	peer := a049CacheTestConfig("peer", "uid-peer-only", 1)
	peer.Spec.BGP.Routers[0].Neighbors[0].Password = "resolved-password"

	before := validationConversionCache.entries.Len()
	want := validateUncached([]v1beta1.FRRConfiguration{secretCfg, peer})
	got := validateCached([]v1beta1.FRRConfiguration{secretCfg, peer})
	if (got == nil) != (want == nil) || (got != nil && got.Error() != want.Error()) {
		t.Fatalf("cached error = %v, uncached error = %v", got, want)
	}
	if after := validationConversionCache.entries.Len(); after != before {
		t.Fatalf("secret-bearing validation populated the cache: %d -> %d entries", before, after)
	}
}

func TestValidateDoesNotMutateInputs(t *testing.T) {
	resetValidationConversionCache()

	withSecret := a049CacheTestConfig("secret", "uid-mutation-secret", 1)
	withSecret.Spec.BGP.Routers[0].Neighbors[0].PasswordSecret = v1beta1.SecretReference{Name: "bgp-secret"}
	withSecret.Spec.BGP.Routers[0].Neighbors[0].Password = ""
	peer := a049CacheTestConfig("peer", "uid-mutation-peer", 1)
	peer.Spec.BGP.Routers[0].Neighbors[0].Password = "resolved-password"

	rich := a049CacheTestConfig("rich", "uid-mutation-rich", 1)
	rich.Spec.Raw = v1beta1.RawConfig{Config: "log stdout"}
	rich.Spec.BGP.Routers[0].Imports = []v1beta1.Import{{VRF: "blue"}}
	rich.Spec.BGP.Routers[0].EVPN = &v1beta1.EVPNConfig{
		AdvertiseVNIs: ptr.To(v1beta1.VNIAdvertisementAll),
		L2VNIs: []v1beta1.L2VNI{{
			VNI: 100,
			VNIProperties: v1beta1.VNIProperties{
				RD:        "65001:100",
				ImportRTs: []v1beta1.ImportRouteTarget{"65001:100"},
				ExportRTs: []v1beta1.ExportRouteTarget{"65001:100"},
			},
		}},
	}
	rich.Spec.BGP.Routers[0].Neighbors[0].ToReceive = v1beta1.Receive{
		Allowed: v1beta1.AllowedInPrefixes{
			Prefixes: []v1beta1.PrefixSelector{{Prefix: "198.51.100.0/24", LE: 32, GE: 24}},
			Mode:     v1beta1.AllowRestricted,
		},
	}

	for _, cfgs := range [][]v1beta1.FRRConfiguration{
		{a049CacheTestConfig("plain", "uid-mutation-plain", 1)},
		{rich},
		{withSecret, peer},
	} {
		original := deepCopyConfigs(cfgs)
		_ = validateCached(cfgs)
		if !reflect.DeepEqual(cfgs, original) {
			t.Fatalf("Validate mutated its input:\n got %#v\nwant %#v", cfgs, original)
		}
	}
}

func TestValidateConversionCacheErrorCaching(t *testing.T) {
	resetValidationConversionCache()

	cfg := a049CacheTestConfig("invalid", "uid-invalid-cached", 1)
	cfg.Spec.BGP.Routers[0].Neighbors[0].Address = ""
	key := conversionCacheKey{uid: "uid-invalid-cached", generation: 1}

	for i := range 2 {
		err := validateCached([]v1beta1.FRRConfiguration{cfg})
		if err == nil || !strings.Contains(err.Error(), "no address and no interface") {
			t.Fatalf("call %d: expected cached invalid-neighbor error, got %v", i, err)
		}
		validationConversionCache.Lock()
		cached, ok := validationConversionCache.entries.Get(key)
		validationConversionCache.Unlock()
		if !ok {
			t.Fatalf("call %d: expected an error entry in the cache", i)
		}
		if cached.(*convertedConfig).err == nil {
			t.Fatalf("call %d: expected cached error", i)
		}
	}
}

func TestValidateConversionCacheConcurrent(t *testing.T) {
	resetValidationConversionCache()

	cfgs := make([]v1beta1.FRRConfiguration, 0, 32)
	for i := range 32 {
		cfg := a049CacheTestConfig(fmt.Sprintf("cfg-%d", i), fmt.Sprintf("uid-concurrent-%d", i), 1)
		cfg.Spec.BGP.Routers[0].Neighbors[0].Address = fmt.Sprintf("192.0.2.%d", i+1)
		cfgs = append(cfgs, cfg)
	}

	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 25 {
				if err := validateCached(cfgs); err != nil {
					errs <- err
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent validation failed: %v", err)
	}
}

func TestConversionCacheEligible(t *testing.T) {
	cfg := a049CacheTestConfig("eligible", "uid-eligible", 1)
	if !conversionCacheEligible(cfg) {
		t.Fatal("expected UID/generation config to be eligible")
	}
	noUID := cfg
	noUID.UID = ""
	if conversionCacheEligible(noUID) {
		t.Fatal("expected empty UID to be ineligible")
	}
	noGeneration := cfg
	noGeneration.Generation = 0
	if conversionCacheEligible(noGeneration) {
		t.Fatal("expected zero generation to be ineligible")
	}
	withSecret := cfg
	withSecret.Spec.BGP.Routers[0].Neighbors[0].PasswordSecret = v1beta1.SecretReference{Name: "secret"}
	if conversionCacheEligible(withSecret) {
		t.Fatal("expected secret reference to be ineligible")
	}
}

func benchmarkValidateConfigs(b *testing.B, configsPerNode int, stream bool) {
	resetValidationConversionCache()

	configs := make([]v1beta1.FRRConfiguration, 0, configsPerNode+1)
	for i := range configsPerNode {
		cfg := a049CacheTestConfig(fmt.Sprintf("bench-%d-%d", configsPerNode, i), fmt.Sprintf("uid-bench-%d-%d", configsPerNode, i), 1)
		configs = append(configs, cfg)
	}
	list := &v1beta1.FRRConfigurationList{Items: configs}
	candidate := benignAdmissionCandidate()

	b.ReportAllocs()
	b.ResetTimer()
	i := 0
	for b.Loop() {
		if stream {
			fresh := a049CacheTestConfig(fmt.Sprintf("fresh-%d", i), fmt.Sprintf("uid-fresh-%d-%d", configsPerNode, i), 1)
			list.Items = slices.Concat(configs, []v1beta1.FRRConfiguration{fresh})
			i++
		} else {
			list.Items = slices.Concat(configs, []v1beta1.FRRConfiguration{candidate})
		}
		if err := Validate(list); err != nil {
			b.Fatalf("validation failed: %v", err)
		}
	}
}

func BenchmarkValidateConversionCacheScale(b *testing.B) {
	for _, configsPerNode := range []int{100, 250, 500, 750, 1000} {
		b.Run(fmt.Sprintf("perNode=%d", configsPerNode), func(b *testing.B) {
			benchmarkValidateConfigs(b, configsPerNode, false)
		})
	}
}

// BenchmarkValidateConversionCacheStream models a create stream: every
// admission validates the cached population plus one new configuration.
func BenchmarkValidateConversionCacheStream(b *testing.B) {
	for _, configsPerNode := range []int{100, 250, 500, 750, 1000} {
		b.Run(fmt.Sprintf("perNode=%d", configsPerNode), func(b *testing.B) {
			benchmarkValidateConfigs(b, configsPerNode, true)
		})
	}
}

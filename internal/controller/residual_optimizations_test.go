// SPDX-License-Identifier:Apache-2.0

package controller

import (
	"context"
	"fmt"
	"reflect"
	"testing"

	v1beta1 "github.com/metallb/frr-k8s/api/v1beta1"
	"github.com/metallb/frr-k8s/internal/frr"
	"github.com/metallb/frr-k8s/internal/logging"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestAPIFRRConversionCacheWithUnrelatedSecrets(t *testing.T) {
	eligible := a049CacheTestConfig("eligible", "uid-eligible", 1)
	eligible.Spec.BGP.Routers[0].VRF = "eligible"
	secretCfg := a049CacheTestConfig("secret", "uid-secret", 1)
	secretCfg.Spec.BGP.Routers[0].VRF = "secret"
	secretCfg.Spec.BGP.Routers[0].Neighbors[0].PasswordSecret = v1beta1.SecretReference{Name: "bgp-secret"}
	secretCfg.Spec.BGP.Routers[0].Neighbors[0].Password = ""

	secrets := map[string]corev1.Secret{
		"unrelated": {ObjectMeta: metav1.ObjectMeta{Name: "unrelated", Namespace: "default"}},
		"bgp-secret": {
			ObjectMeta: metav1.ObjectMeta{Name: "bgp-secret", Namespace: "default"},
			Type:       corev1.SecretTypeBasicAuth,
			Data:       map[string][]byte{"password": []byte("secret-password")},
		},
	}
	cache := newConversionCache(16)
	conversions := map[string]int{}
	cache.convertFn = func(cfg v1beta1.FRRConfiguration, alwaysBlock []frr.IncomingFilter, secrets map[string]corev1.Secret) *convertedConfig {
		conversions[cfg.Name]++
		return convertConfig(cfg, alwaysBlock, secrets)
	}

	resources := ClusterResources{
		FRRConfigs:      []v1beta1.FRRConfiguration{eligible, secretCfg},
		PasswordSecrets: secrets,
	}
	want, wantErr := apiToFRR(ClusterResources{
		FRRConfigs:      deepCopyConfigs(resources.FRRConfigs),
		PasswordSecrets: secrets,
	}, nil)
	if wantErr != nil {
		t.Fatalf("uncached conversion failed: %v", wantErr)
	}
	for i := range 2 {
		got, err := apiToFRRWithCache(ClusterResources{
			FRRConfigs:      deepCopyConfigs(resources.FRRConfigs),
			PasswordSecrets: secrets,
		}, nil, cache)
		if err != nil {
			t.Fatalf("call %d: cached conversion failed: %v", i, err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("call %d: cached config differs from uncached config", i)
		}
	}
	if conversions["eligible"] != 1 {
		t.Fatalf("eligible config converted %d times, want 1", conversions["eligible"])
	}
	if conversions["secret"] != 2 {
		t.Fatalf("secret-bearing config converted %d times, want 2", conversions["secret"])
	}
}

func TestAPIFRRConversionCacheSecretUpdateBypass(t *testing.T) {
	secretCfg := a049CacheTestConfig("secret", "uid-secret-update", 1)
	secretCfg.Spec.BGP.Routers[0].Neighbors[0].PasswordSecret = v1beta1.SecretReference{Name: "bgp-secret"}
	secretCfg.Spec.BGP.Routers[0].Neighbors[0].Password = ""

	secrets := map[string]corev1.Secret{
		"bgp-secret": {
			ObjectMeta: metav1.ObjectMeta{Name: "bgp-secret", Namespace: "default"},
			Type:       corev1.SecretTypeBasicAuth,
			Data:       map[string][]byte{"password": []byte("first")},
		},
	}
	cache := newConversionCache(16)
	resources := ClusterResources{
		FRRConfigs:      []v1beta1.FRRConfiguration{secretCfg},
		PasswordSecrets: secrets,
	}

	first, err := apiToFRRWithCache(ClusterResources{
		FRRConfigs:      deepCopyConfigs(resources.FRRConfigs),
		PasswordSecrets: secrets,
	}, nil, cache)
	if err != nil {
		t.Fatalf("first conversion failed: %v", err)
	}
	secrets["bgp-secret"] = corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "bgp-secret", Namespace: "default"},
		Type:       corev1.SecretTypeBasicAuth,
		Data:       map[string][]byte{"password": []byte("second")},
	}
	second, err := apiToFRRWithCache(ClusterResources{
		FRRConfigs:      deepCopyConfigs(resources.FRRConfigs),
		PasswordSecrets: secrets,
	}, nil, cache)
	if err != nil {
		t.Fatalf("second conversion failed: %v", err)
	}

	want, err := apiToFRR(ClusterResources{
		FRRConfigs:      deepCopyConfigs(resources.FRRConfigs),
		PasswordSecrets: secrets,
	}, nil)
	if err != nil {
		t.Fatalf("uncached conversion failed: %v", err)
	}
	if !reflect.DeepEqual(second, want) {
		t.Fatal("secret update was not reflected through the cache")
	}
	if first.Routers[0].Neighbors[0].Password == second.Routers[0].Neighbors[0].Password {
		t.Fatal("secret-bearing conversion was incorrectly cached")
	}
}

func TestAPIFRRConversionCacheSecretErrors(t *testing.T) {
	secretCfg := a049CacheTestConfig("secret", "uid-secret-missing", 1)
	secretCfg.Spec.BGP.Routers[0].Neighbors[0].PasswordSecret = v1beta1.SecretReference{Name: "missing"}
	secretCfg.Spec.BGP.Routers[0].Neighbors[0].Password = ""

	cache := newConversionCache(16)
	resources := ClusterResources{
		FRRConfigs:      []v1beta1.FRRConfiguration{secretCfg},
		PasswordSecrets: map[string]corev1.Secret{"unrelated": {ObjectMeta: metav1.ObjectMeta{Name: "unrelated"}}},
	}
	for i := range 2 {
		got, gotErr := apiToFRRWithCache(ClusterResources{
			FRRConfigs:      deepCopyConfigs(resources.FRRConfigs),
			PasswordSecrets: resources.PasswordSecrets,
		}, nil, cache)
		want, wantErr := apiToFRR(ClusterResources{
			FRRConfigs:      deepCopyConfigs(resources.FRRConfigs),
			PasswordSecrets: resources.PasswordSecrets,
		}, nil)
		if (gotErr == nil) != (wantErr == nil) || (gotErr != nil && gotErr.Error() != wantErr.Error()) {
			t.Fatalf("call %d: cached error = %v, uncached error = %v", i, gotErr, wantErr)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("call %d: cached config differs from uncached config", i)
		}
	}
}

func TestFilterConfigsForNodeShallowResultIsReadOnly(t *testing.T) {
	cfg := a049CacheTestConfig("rich", "uid-rich", 1)
	cfg.Spec.NodeSelector = validSelector("node-a")
	cfg.Spec.Raw = v1beta1.RawConfig{Config: "log stdout"}
	cfg.Spec.BGP.Routers[0].Imports = []v1beta1.Import{{VRF: "blue"}}
	cfg.Spec.BGP.Routers = append(cfg.Spec.BGP.Routers, v1beta1.Router{ASN: 65001, ID: "192.0.2.2", VRF: "blue"})
	cfg.Spec.BGP.Routers[0].EVPN = &v1beta1.EVPNConfig{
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
	cfg.Spec.BGP.Routers[0].Neighbors[0].ToReceive = v1beta1.Receive{
		Allowed: v1beta1.AllowedInPrefixes{
			Prefixes: []v1beta1.PrefixSelector{{Prefix: "198.51.100.0/24", LE: 32, GE: 24}},
			Mode:     v1beta1.AllowRestricted,
		},
	}
	cfg.Spec.BGP.Routers[0].Neighbors[0].AddressFamilies = []v1beta1.AddressFamily{"unicast", "evpn"}
	cfgs := []v1beta1.FRRConfiguration{cfg}
	before := deepCopyConfigs(cfgs)

	matching, err := configsForNodeWithCache(cfgs, map[string]string{"kubernetes.io/hostname": "node-a"}, nil)
	if err != nil {
		t.Fatalf("filtering failed: %v", err)
	}
	if len(matching) != 1 {
		t.Fatalf("got %d matching configs, want 1", len(matching))
	}
	if &matching[0].Spec.BGP.Routers[0] != &cfgs[0].Spec.BGP.Routers[0] {
		t.Fatal("expected the reconcile path to reuse the informer router slice")
	}

	cache := newConversionCache(16)
	for i := range 2 {
		if _, err := apiToFRRWithCache(ClusterResources{FRRConfigs: matching}, nil, cache); err != nil {
			t.Fatalf("call %d: conversion failed: %v", i, err)
		}
	}
	if !reflect.DeepEqual(cfgs, before) {
		t.Fatal("conversion mutated shallow informer aliases")
	}
}

func TestValidateDoesNotMutateShallowInputs(t *testing.T) {
	cfg := a049CacheTestConfig("rich", "uid-validate-shallow", 1)
	cfg.Spec.Raw = v1beta1.RawConfig{Config: "log stdout"}
	cfg.Spec.BGP.Routers[0].Imports = []v1beta1.Import{{VRF: "blue"}}
	cfg.Spec.BGP.Routers = append(cfg.Spec.BGP.Routers, v1beta1.Router{ASN: 65001, ID: "192.0.2.2", VRF: "blue"})
	cfg.Spec.BGP.Routers[0].Neighbors[0].AddressFamilies = []v1beta1.AddressFamily{"unicast", "evpn"}
	cfg.Spec.BGP.Routers[0].EVPN = &v1beta1.EVPNConfig{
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

	withSecret := a049CacheTestConfig("secret", "uid-validate-shallow-secret", 1)
	withSecret.Spec.BGP.Routers[0].Neighbors[0].PasswordSecret = v1beta1.SecretReference{Name: "bgp-secret"}
	withSecret.Spec.BGP.Routers[0].Neighbors[0].Password = ""
	peer := a049CacheTestConfig("peer", "uid-validate-shallow-peer", 1)
	peer.Spec.BGP.Routers[0].Neighbors[0].Password = "resolved-password"

	for _, cfgs := range [][]v1beta1.FRRConfiguration{{cfg}, {withSecret, peer}} {
		before := deepCopyConfigs(cfgs)
		if err := Validate(&v1beta1.FRRConfigurationList{Items: cfgs}); err != nil {
			t.Fatalf("validation failed: %v", err)
		}
		if !reflect.DeepEqual(cfgs, before) {
			t.Fatal("Validate mutated shallow informer aliases")
		}
	}
}

func TestReconcileUsesConversionCache(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := v1beta1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	cfg := a049CacheTestConfig("cfg", "uid-reconcile-cache", 1)
	cfg.Spec.NodeSelector = validSelector("node-a")
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
		Name:   "node-a",
		Labels: map[string]string{"kubernetes.io/hostname": "node-a"},
	}}
	unrelatedSecret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "unrelated", Namespace: "default"}}
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(node, &cfg, unrelatedSecret).Build()

	cache := newConversionCache(16)
	conversions := 0
	cache.convertFn = func(cfg v1beta1.FRRConfiguration, alwaysBlock []frr.IncomingFilter, secrets map[string]corev1.Secret) *convertedConfig {
		conversions++
		return convertConfig(cfg, alwaysBlock, secrets)
	}
	reconciler := &FRRConfigurationReconciler{
		Client:          k8sClient,
		Scheme:          scheme,
		FRRHandler:      &fakeFRR{},
		NodeName:        "node-a",
		Namespace:       "default",
		ReloadStatus:    func() {},
		DefaultLogLevel: logging.LevelInfo,
		conversionCache: cache,
	}

	for i := range 2 {
		if _, err := reconciler.Reconcile(context.Background(), ctrl.Request{}); err != nil {
			t.Fatalf("reconcile %d failed: %v", i, err)
		}
	}
	if conversions != 1 {
		t.Fatalf("conversion ran %d times across two reconciles, want 1", conversions)
	}
}

func BenchmarkAPIFRRConversionCache(b *testing.B) {
	configs := make([]v1beta1.FRRConfiguration, 0, 750)
	for i := range 750 {
		cfg := a049CacheTestConfig("bench", fmt.Sprintf("uid-bench-%d", i), 1)
		cfg.Spec.BGP.Routers[0].VRF = fmt.Sprintf("vrf-%d", i)
		configs = append(configs, cfg)
	}
	secrets := map[string]corev1.Secret{
		"unrelated": {ObjectMeta: metav1.ObjectMeta{Name: "unrelated", Namespace: "default"}},
	}
	resources := ClusterResources{FRRConfigs: configs, PasswordSecrets: secrets}

	b.Run("uncached", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, err := apiToFRR(resources, nil); err != nil {
				b.Fatal(err)
			}
		}
	})
	cache := newConversionCache(conversionCacheSize)
	b.Run("cached", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, err := apiToFRRWithCache(resources, nil, cache); err != nil {
				b.Fatal(err)
			}
		}
	})
}

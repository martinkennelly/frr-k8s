// SPDX-License-Identifier:Apache-2.0

package controller

import (
	"testing"

	v1beta1 "github.com/metallb/frr-k8s/api/v1beta1"
)

func TestValidateAdmissionCandidateBypassesConversionCache(t *testing.T) {
	resetValidationConversionCache()

	persisted := a049CacheTestConfig("persisted", "uid-persisted", 1)
	candidate := a049CacheTestConfig("candidate", "uid-candidate", 2)
	candidate.Spec.BGP.Routers[0].VRF = "candidate"

	list := &v1beta1.FRRConfigurationList{Items: []v1beta1.FRRConfiguration{persisted, candidate}}
	if err := Validate(list); err != nil {
		t.Fatalf("first validation failed: %v", err)
	}

	validationConversionCache.Lock()
	_, persistedCached := validationConversionCache.entries.Get(conversionCacheKey{uid: "uid-persisted", generation: 1})
	_, candidateCached := validationConversionCache.entries.Get(conversionCacheKey{uid: "uid-candidate", generation: 2})
	validationConversionCache.Unlock()

	if !persistedCached {
		t.Fatal("expected the persisted configuration to be cached")
	}
	if candidateCached {
		t.Fatal("expected the admission candidate to bypass the cache")
	}
}

func TestValidateAdmissionCandidateDoesNotPoisonPersistedCache(t *testing.T) {
	resetValidationConversionCache()

	// A denied UPDATE candidate at generation 2 must not populate the cache.
	candidate := a049CacheTestConfig("poison", "uid-poison", 2)
	candidate.Spec.BGP.Routers[0].Neighbors[0].Address = ""
	candidateList := &v1beta1.FRRConfigurationList{Items: []v1beta1.FRRConfiguration{candidate}}
	if err := Validate(candidateList); err == nil {
		t.Fatal("expected the candidate to fail")
	}

	// The corrected object is later persisted and validated as an existing
	// configuration (not the last item) at the same UID/generation.
	persisted := a049CacheTestConfig("poison", "uid-poison", 2)
	persisted.Spec.BGP.Routers[0].Neighbors[0].Address = "192.0.2.2"
	list := &v1beta1.FRRConfigurationList{Items: []v1beta1.FRRConfiguration{persisted, benignAdmissionCandidate()}}
	if err := Validate(list); err != nil {
		t.Fatalf("persisted configuration reused the denied candidate conversion: %v", err)
	}
}

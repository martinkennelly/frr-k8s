// SPDX-License-Identifier:Apache-2.0

package controller

import (
	"testing"

	v1beta1 "github.com/metallb/frr-k8s/api/v1beta1"
)

func TestAdmissionRetrySameGenerationRepro(t *testing.T) {
	resetValidationConversionCache()

	cfg := a049CacheTestConfig("retry", "uid-retry", 2)
	cfg.Spec.BGP.Routers[0].Neighbors[0].Address = ""
	list := &v1beta1.FRRConfigurationList{Items: []v1beta1.FRRConfiguration{cfg}}
	if err := Validate(list); err == nil {
		t.Fatal("expected the first candidate to fail")
	}

	cfg.Spec.BGP.Routers[0].Neighbors[0].Address = "192.0.2.2"
	list.Items[0] = cfg
	if err := Validate(list); err != nil {
		t.Fatalf("corrected retry reused the failed candidate conversion: %v", err)
	}
}

func TestAdmissionRetrySameGenerationStaleSuccessRepro(t *testing.T) {
	resetValidationConversionCache()

	cfg := a049CacheTestConfig("retry-valid", "uid-retry-valid", 2)
	list := &v1beta1.FRRConfigurationList{Items: []v1beta1.FRRConfiguration{cfg}}
	if err := Validate(list); err != nil {
		t.Fatalf("expected the first candidate to pass: %v", err)
	}

	cfg.Spec.BGP.Routers[0].Neighbors[0].Address = ""
	list.Items[0] = cfg
	if err := Validate(list); err == nil {
		t.Fatal("invalid retry reused the prior candidate success")
	}
}

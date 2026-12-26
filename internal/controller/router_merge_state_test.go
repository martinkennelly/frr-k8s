// SPDX-License-Identifier:Apache-2.0

package controller

import (
	"fmt"
	"math/rand"
	"reflect"
	"testing"

	"github.com/metallb/frr-k8s/internal/frr"
	"github.com/metallb/frr-k8s/internal/ipfamily"
)

func randomRouter(rng *rand.Rand, vrf string) *frr.RouterConfig {
	r := &frr.RouterConfig{
		MyASN:    64512,
		VRF:      vrf,
		RouterID: []string{"", "", "1.1.1.1"}[rng.Intn(3)],
	}
	neighborAddrs := []string{"10.0.0.1", "10.0.0.2", "10.0.0.3"}
	for i := 0; i < rng.Intn(5); i++ {
		addr := neighborAddrs[rng.Intn(len(neighborAddrs))]
		n := &frr.NeighborConfig{
			IPFamily: ipfamily.IPv4,
			Addr:     addr,
			ASN:      "64512",
			Port:     clonePtr(new(uint16)),
			Incoming: frr.AllowedIn{
				PrefixesV4: []frr.IncomingFilter{
					testIncomingFilter(fmt.Sprintf("10.%d.0.0/24", rng.Intn(8)), 24, 0),
				},
			},
			Outgoing: frr.AllowedOut{
				PrefixesV4: []string{fmt.Sprintf("192.168.%d.0/24", rng.Intn(8))},
			},
			AddressFamilies: []string{"ipv4-unicast"},
		}
		if rng.Intn(4) == 0 {
			n.Incoming.All = true
		}
		if rng.Intn(4) == 0 {
			n.BFDProfile = "default"
		}
		r.Neighbors = append(r.Neighbors, n)
	}
	if rng.Intn(3) == 0 {
		r.EVPN = &frr.EVPNConfig{AdvertiseSVI: rng.Intn(2) == 0}
	}
	return r
}

func TestRouterMergeStateMatchesPairwise(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	for trial := 0; trial < 200; trial++ {
		routers := make([]*frr.RouterConfig, 1+rng.Intn(7))
		for i := range routers {
			routers[i] = randomRouter(rng, "vrf-a")
		}

		var pairwise *frr.RouterConfig
		var state *routerMergeState
		for i, r := range routers {
			if i == 0 {
				pairwise = cloneRouterConfig(r)
				state = newRouterMergeState(cloneRouterConfig(r))
				continue
			}

			want, wantErr := mergeRouterSettings(pairwise, cloneRouterConfig(r))
			gotErr := state.merge(cloneRouterConfig(r))
			if (wantErr == nil) != (gotErr == nil) {
				t.Fatalf("trial %d step %d: error mismatch: pairwise=%v accumulator=%v", trial, i, wantErr, gotErr)
			}
			if wantErr != nil {
				if wantErr.Error() != gotErr.Error() {
					t.Fatalf("trial %d step %d: error text mismatch: pairwise=%q accumulator=%q", trial, i, wantErr, gotErr)
				}
				break
			}
			pairwise = want
			state.finalizeNeighbors()
			if !reflect.DeepEqual(state.router, pairwise) {
				t.Fatalf("trial %d step %d: router mismatch:\naccumulator: %#v\npairwise:    %#v", trial, i, state.router, pairwise)
			}
		}
	}
}

func BenchmarkRouterMergeNeighborsPairwise(b *testing.B) {
	base := benchmarkNeighborRouters(100, 50)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		var merged *frr.RouterConfig
		for _, r := range base {
			if merged == nil {
				merged = cloneRouterConfig(r)
				continue
			}
			merged, _ = mergeRouterSettings(merged, cloneRouterConfig(r))
		}
	}
}

func BenchmarkRouterMergeNeighborsAccumulator(b *testing.B) {
	base := benchmarkNeighborRouters(100, 50)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		var state *routerMergeState
		for _, r := range base {
			if state == nil {
				state = newRouterMergeState(cloneRouterConfig(r))
				continue
			}
			_ = state.merge(cloneRouterConfig(r))
		}
		state.finalizeNeighbors()
	}
}

func benchmarkNeighborRouters(routers, neighbors int) []*frr.RouterConfig {
	res := make([]*frr.RouterConfig, routers)
	for i := range res {
		r := &frr.RouterConfig{MyASN: 64512, VRF: "vrf-a"}
		for j := 0; j < neighbors; j++ {
			r.Neighbors = append(r.Neighbors, &frr.NeighborConfig{
				IPFamily: ipfamily.IPv4,
				Addr:     fmt.Sprintf("10.%d.%d.%d", i/256, i%256, j),
				ASN:      "64512",
			})
		}
		res[i] = r
	}
	return res
}

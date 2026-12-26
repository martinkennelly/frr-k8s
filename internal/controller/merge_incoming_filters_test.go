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

// mergeIncomingFiltersLegacy is the pre-optimization implementation. The
// optimized merge must stay byte-for-byte equivalent to it.
func mergeIncomingFiltersLegacy(curr, toMerge []frr.IncomingFilter) []frr.IncomingFilter {
	all := curr
	all = append(all, toMerge...)
	if len(all) == 0 {
		return []frr.IncomingFilter{}
	}
	mergedIn := map[string]*frr.IncomingFilter{}
	for _, a := range all {
		f := a
		key := fmt.Sprintf("%s%d%d", f.Prefix, f.LE, f.GE)
		mergedIn[key] = &f
	}
	return sortMapPtr(mergedIn)
}

func testIncomingFilter(prefix string, le, ge uint32) frr.IncomingFilter {
	return frr.IncomingFilter{
		IPFamily: ipfamily.ForCIDRString(prefix),
		Prefix:   prefix,
		LE:       le,
		GE:       ge,
	}
}

func TestMergeIncomingFiltersMatchesLegacy(t *testing.T) {
	collisionA := testIncomingFilter("10.0.0.0/2", 40, 0)
	collisionB := testIncomingFilter("10.0.0.0/24", 0, 0)
	if fmt.Sprintf("%s%d%d", collisionA.Prefix, collisionA.LE, collisionA.GE) !=
		fmt.Sprintf("%s%d%d", collisionB.Prefix, collisionB.LE, collisionB.GE) {
		t.Fatal("test collision keys do not collide")
	}

	tests := []struct {
		name  string
		curr  []frr.IncomingFilter
		merge []frr.IncomingFilter
	}{
		{name: "both nil"},
		{name: "curr nil", merge: []frr.IncomingFilter{testIncomingFilter("10.0.0.0/24", 24, 0)}},
		{name: "merge nil", curr: []frr.IncomingFilter{testIncomingFilter("10.0.0.0/24", 24, 0)}},
		{
			name:  "duplicates across inputs",
			curr:  []frr.IncomingFilter{testIncomingFilter("10.0.0.0/24", 24, 0), testIncomingFilter("10.0.1.0/24", 24, 0)},
			merge: []frr.IncomingFilter{testIncomingFilter("10.0.0.0/24", 24, 0), testIncomingFilter("10.0.2.0/24", 24, 0)},
		},
		{
			name:  "duplicates within input",
			curr:  []frr.IncomingFilter{testIncomingFilter("10.0.0.0/24", 24, 0), testIncomingFilter("10.0.0.0/24", 24, 0)},
			merge: []frr.IncomingFilter{testIncomingFilter("10.0.1.0/24", 24, 0), testIncomingFilter("10.0.1.0/24", 24, 0)},
		},
		{
			name:  "cross-field key collision",
			curr:  []frr.IncomingFilter{collisionA},
			merge: []frr.IncomingFilter{collisionB},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			want := mergeIncomingFiltersLegacy(append([]frr.IncomingFilter{}, tt.curr...), append([]frr.IncomingFilter{}, tt.merge...))
			got := mergeIncomingFilters(append([]frr.IncomingFilter{}, tt.curr...), append([]frr.IncomingFilter{}, tt.merge...))
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("optimized merge differs from legacy:\n got: %#v\nwant: %#v", got, want)
			}
		})
	}
}

func TestMergeIncomingFiltersChainMatchesLegacy(t *testing.T) {
	rng := rand.New(rand.NewSource(42))
	prefixes := []string{
		"10.0.0.0/24", "10.0.1.0/24", "10.0.2.0/24", "10.0.0.0/2",
		"10.0.0.0/24", "192.168.0.0/16", "2001:db8::/64", "2001:db8:1::/64",
	}
	randomFilter := func() frr.IncomingFilter {
		return testIncomingFilter(prefixes[rng.Intn(len(prefixes))], uint32(rng.Intn(4)), uint32(rng.Intn(3)))
	}

	var legacy, optimized []frr.IncomingFilter
	for i := 0; i < 200; i++ {
		batch := make([]frr.IncomingFilter, rng.Intn(5))
		for j := range batch {
			batch[j] = randomFilter()
		}
		legacy = mergeIncomingFiltersLegacy(legacy, batch)
		optimized = mergeIncomingFilters(optimized, batch)
		if !reflect.DeepEqual(optimized, legacy) {
			t.Fatalf("step %d: optimized merge differs from legacy:\n got: %#v\nwant: %#v", i, optimized, legacy)
		}
	}
}

func BenchmarkMergeIncomingFiltersAccumulating(b *testing.B) {
	configs := make([][]frr.IncomingFilter, 750)
	for i := range configs {
		configs[i] = []frr.IncomingFilter{
			testIncomingFilter(fmt.Sprintf("10.%d.%d.0/24", i/256, i%256), 24, 0),
			testIncomingFilter(fmt.Sprintf("10.%d.%d.0/25", i/256, i%256), 25, 0),
		}
	}

	for _, tc := range []struct {
		name  string
		merge func(curr, toMerge []frr.IncomingFilter) []frr.IncomingFilter
	}{
		{name: "legacy", merge: mergeIncomingFiltersLegacy},
		{name: "optimized", merge: mergeIncomingFilters},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				var acc []frr.IncomingFilter
				for _, cfg := range configs {
					acc = tc.merge(acc, cfg)
				}
				if len(acc) != len(configs)*2 {
					b.Fatalf("expected %d filters, got %d", len(configs)*2, len(acc))
				}
			}
		})
	}
}

func BenchmarkMergeIncomingFiltersEmptyIncoming(b *testing.B) {
	acc := make([]frr.IncomingFilter, 0, 1500)
	for i := range 1500 {
		acc = append(acc, testIncomingFilter(fmt.Sprintf("10.%d.%d.0/24", i/256, i%256), 24, 0))
	}
	acc = canonicalizeIncomingFilters(acc)

	for _, tc := range []struct {
		name  string
		merge func(curr, toMerge []frr.IncomingFilter) []frr.IncomingFilter
	}{
		{name: "legacy", merge: mergeIncomingFiltersLegacy},
		{name: "optimized", merge: mergeIncomingFilters},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if got := tc.merge(acc, nil); len(got) != len(acc) {
					b.Fatalf("expected %d filters, got %d", len(acc), len(got))
				}
			}
		})
	}
}

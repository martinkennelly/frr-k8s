/*
Copyright 2023.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"context"
	"io"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/onsi/gomega/gstruct"

	frrk8sv1beta1 "github.com/metallb/frr-k8s/api/v1beta1"
	"github.com/metallb/frr-k8s/internal/frr"
	"github.com/metallb/frr-k8s/internal/logging"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// These tests use Ginkgo (BDD-style Go testing framework). Refer to
// http://onsi.github.io/ginkgo/ to learn more about Ginkgo.

var (
	fakeStatus        = &fakeFRRStatus{}
	updateChan        chan event.GenericEvent
	fakeConversionRes = &fakeConversionResult{}
)

type fakeFRRStatus struct {
	lastApplied        string
	lastReloadResult   string
	lastReloadRevision string
}

func (f *fakeFRRStatus) GetStatus() frr.Status {
	return frr.Status{
		Current:            f.lastApplied,
		LastReloadResult:   f.lastReloadResult,
		LastReloadRevision: f.lastReloadRevision,
	}
}

type fakeConversionResult struct {
	result   string
	revision string
}

func (f *fakeConversionResult) ConversionStatus() (string, string) {
	return f.result, f.revision
}

var _ = Describe("Frrk8s node status", func() {
	Context("when a FRRConfiguration is created", func() {

		It("should report the status when notified", func() {
			fakeStatus.lastApplied = "foo"
			fakeStatus.lastReloadResult = "baz"
			fakeStatus.lastReloadRevision = "previous-input"

			updateChan <- NewStateEvent()
			lastGeneration := ""

			Eventually(func() frrk8sv1beta1.FRRNodeState {
				nodeStatusList := frrk8sv1beta1.FRRNodeStateList{}
				err := k8sClient.List(context.Background(), &nodeStatusList)
				Expect(err).ToNot(HaveOccurred())
				if len(nodeStatusList.Items) != 1 {
					return frrk8sv1beta1.FRRNodeState{}
				}
				lastGeneration = nodeStatusList.Items[0].ResourceVersion
				return nodeStatusList.Items[0]
			}, 5*time.Second, time.Second).Should(
				gstruct.MatchFields(gstruct.IgnoreExtras, gstruct.Fields{
					"ObjectMeta": gstruct.MatchFields(gstruct.IgnoreExtras, gstruct.Fields{
						"Name": Equal(testNodeName),
					}),
					"Status": gstruct.MatchFields(gstruct.IgnoreExtras, gstruct.Fields{
						"RunningConfig":    Equal("foo"),
						"LastReloadResult": Equal("baz"),
					}),
				}))

			updateChan <- NewStateEvent()
			Consistently(func() string {
				nodeStatusList := frrk8sv1beta1.FRRNodeStateList{}
				err := k8sClient.List(context.Background(), &nodeStatusList)
				Expect(err).ToNot(HaveOccurred())
				if len(nodeStatusList.Items) != 1 {
					return ""
				}
				return nodeStatusList.Items[0].ResourceVersion
			}, 5*time.Second, time.Second).Should(
				Equal(lastGeneration))

			fakeStatus.lastReloadResult = "error"
			updateChan <- NewStateEvent()

			Eventually(func() frrk8sv1beta1.FRRNodeState {
				nodeStatusList := frrk8sv1beta1.FRRNodeStateList{}
				err := k8sClient.List(context.Background(), &nodeStatusList)
				Expect(err).ToNot(HaveOccurred())
				if len(nodeStatusList.Items) != 1 {
					return frrk8sv1beta1.FRRNodeState{}
				}
				return nodeStatusList.Items[0]
			}, time.Minute, 5*time.Second).Should(
				gstruct.MatchFields(gstruct.IgnoreExtras, gstruct.Fields{
					"ObjectMeta": gstruct.MatchFields(gstruct.IgnoreExtras, gstruct.Fields{
						"Name": Equal(testNodeName),
					}),
					"Status": gstruct.MatchFields(gstruct.IgnoreExtras, gstruct.Fields{
						"RunningConfig":    Equal("foo"),
						"LastReloadResult": Equal("error"),
					}),
				}))

			fakeConversionRes.result = "aaaa"
			fakeConversionRes.revision = "new-input"
			updateChan <- NewStateEvent()

			Eventually(func() frrk8sv1beta1.FRRNodeState {
				nodeStatusList := frrk8sv1beta1.FRRNodeStateList{}
				err := k8sClient.List(context.Background(), &nodeStatusList)
				Expect(err).ToNot(HaveOccurred())
				if len(nodeStatusList.Items) != 1 {
					return frrk8sv1beta1.FRRNodeState{}
				}
				return nodeStatusList.Items[0]
			}, time.Minute, 5*time.Second).Should(
				gstruct.MatchFields(gstruct.IgnoreExtras, gstruct.Fields{
					"ObjectMeta": gstruct.MatchFields(gstruct.IgnoreExtras, gstruct.Fields{
						"Name": Equal(testNodeName),
					}),
					"Status": gstruct.MatchFields(gstruct.IgnoreExtras, gstruct.Fields{
						"RunningConfig":          Equal("foo"),
						"LastReloadResult":       Equal("error"),
						"LastConversionResult":   Equal("aaaa"),
						"LastConversionRevision": Equal("new-input"),
						"LastReloadRevision":     Equal("previous-input"),
					}),
				}))

		})

		It("should obfuscate the passwords", func() {
			fakeStatus.lastApplied = "foo\n password supersecret\n"

			updateChan <- NewStateEvent()

			Eventually(func() frrk8sv1beta1.FRRNodeState {
				nodeStatusList := frrk8sv1beta1.FRRNodeStateList{}
				err := k8sClient.List(context.Background(), &nodeStatusList)
				Expect(err).ToNot(HaveOccurred())
				if len(nodeStatusList.Items) != 1 {
					return frrk8sv1beta1.FRRNodeState{}
				}
				return nodeStatusList.Items[0]
			}, time.Minute, time.Second).Should(
				gstruct.MatchFields(gstruct.IgnoreExtras, gstruct.Fields{
					"ObjectMeta": gstruct.MatchFields(gstruct.IgnoreExtras, gstruct.Fields{
						"Name": Equal(testNodeName),
					}),
					"Status": gstruct.MatchFields(gstruct.IgnoreExtras, gstruct.Fields{
						"RunningConfig": Equal("foo\n password <retracted>\n"),
					}),
				}))
		})
	})
})

func TestClean(t *testing.T) {
	toClean := "foo\n password supersecret\n"
	cleaned := cleanPasswords(toClean)
	if cleaned != "foo\n password <retracted>\n" {
		t.Fatalf("Expected foo\n password <retracted> got %s", cleaned)
	}
}

func TestMirrorRevisions(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := frrk8sv1beta1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	state := &frrk8sv1beta1.FRRNodeState{ObjectMeta: metav1.ObjectMeta{Name: "node"}}
	client := fake.NewClientBuilder().WithScheme(scheme).WithObjects(state).Build()
	reconciler := &FRRStateReconciler{Client: client}
	ctx := context.Background()
	key := types.NamespacedName{Name: "node"}

	// Simulate a CRD that pruned the revision status fields.
	if err := reconciler.mirrorRevisions(ctx, state, "conversion", "reload"); err != nil {
		t.Fatal(err)
	}
	got := &frrk8sv1beta1.FRRNodeState{}
	if err := client.Get(ctx, key, got); err != nil {
		t.Fatal(err)
	}
	if got.Annotations[conversionRevisionAnnotation] != "conversion" ||
		got.Annotations[reloadRevisionAnnotation] != "reload" {
		t.Fatalf("expected mirrored revisions, got %v", got.Annotations)
	}

	// Once the status fields are persisted, the fallback annotations go away.
	got.Status.LastConversionRevision = "conversion"
	got.Status.LastReloadRevision = "reload"
	if err := reconciler.mirrorRevisions(ctx, got, "conversion", "reload"); err != nil {
		t.Fatal(err)
	}
	if err := client.Get(ctx, key, got); err != nil {
		t.Fatal(err)
	}
	if _, found := got.Annotations[conversionRevisionAnnotation]; found {
		t.Fatalf("expected conversion annotation to be removed, got %v", got.Annotations)
	}
	if _, found := got.Annotations[reloadRevisionAnnotation]; found {
		t.Fatalf("expected reload annotation to be removed, got %v", got.Annotations)
	}
}

func TestReconcilePrunedRevisions(t *testing.T) {
	if err := logging.InitWithWriter(io.Discard); err != nil {
		t.Fatal(err)
	}
	scheme := runtime.NewScheme()
	if err := frrk8sv1beta1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name               string
		conversionRevision string
		reloadRevision     string
		wantAnnotations    map[string]string
	}{
		{
			name:               "aggregate revisions",
			conversionRevision: "conversion",
			reloadRevision:     "reload",
			wantAnnotations: map[string]string{
				conversionRevisionAnnotation: "conversion",
				reloadRevisionAnnotation:     "reload",
			},
		},
		{
			name:           "legacy conversion revision empty",
			reloadRevision: "reload",
			wantAnnotations: map[string]string{
				reloadRevisionAnnotation: "reload",
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			state := &frrk8sv1beta1.FRRNodeState{ObjectMeta: metav1.ObjectMeta{Name: "node"}}
			statusUpdates := 0
			client := fake.NewClientBuilder().WithScheme(scheme).
				WithObjects(state).
				WithStatusSubresource(&frrk8sv1beta1.FRRNodeState{}).
				WithInterceptorFuncs(interceptor.Funcs{
					SubResourceUpdate: func(ctx context.Context, client client.Client, subResourceName string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
						statusUpdates++
						// Simulate a CRD that predates and prunes the revision fields.
						state := obj.(*frrk8sv1beta1.FRRNodeState)
						state.Status.LastConversionRevision = ""
						state.Status.LastReloadRevision = ""
						return client.SubResource(subResourceName).Update(ctx, obj, opts...)
					},
				}).Build()
			reconciler := &FRRStateReconciler{
				Client:           client,
				NodeName:         "node",
				FRRStatus:        &fakeFRRStatus{lastReloadResult: "success", lastReloadRevision: test.reloadRevision},
				ConversionResult: &fakeConversionResult{result: "success", revision: test.conversionRevision},
			}
			request := reconcile.Request{NamespacedName: types.NamespacedName{Name: "node"}}
			for range 2 {
				if _, err := reconciler.Reconcile(context.Background(), request); err != nil {
					t.Fatal(err)
				}
			}
			if statusUpdates != 1 {
				t.Fatalf("expected one status update, got %d", statusUpdates)
			}
			got := &frrk8sv1beta1.FRRNodeState{}
			if err := client.Get(context.Background(), request.NamespacedName, got); err != nil {
				t.Fatal(err)
			}
			for key, value := range test.wantAnnotations {
				if got.Annotations[key] != value {
					t.Fatalf("expected annotation %s=%q, got %v", key, value, got.Annotations)
				}
			}
		})
	}
}

func TestReconcilePartiallyPrunedRevisions(t *testing.T) {
	if err := logging.InitWithWriter(io.Discard); err != nil {
		t.Fatal(err)
	}
	scheme := runtime.NewScheme()
	if err := frrk8sv1beta1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	request := reconcile.Request{NamespacedName: types.NamespacedName{Name: "node"}}
	state := &frrk8sv1beta1.FRRNodeState{ObjectMeta: metav1.ObjectMeta{
		Name:        request.Name,
		Annotations: map[string]string{conversionRevisionAnnotation: "old"},
	}}
	statusUpdates, patches := 0, 0
	pruneReload := true
	fakeClient := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(state).
		WithStatusSubresource(&frrk8sv1beta1.FRRNodeState{}).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourceUpdate: func(ctx context.Context, c client.Client, subresource string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
				statusUpdates++
				if pruneReload {
					obj.(*frrk8sv1beta1.FRRNodeState).Status.LastReloadRevision = ""
				}
				return c.SubResource(subresource).Update(ctx, obj, opts...)
			},
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				patches++
				return c.Patch(ctx, obj, patch, opts...)
			},
		}).Build()
	conversion := &fakeConversionResult{result: "success"}
	reconciler := &FRRStateReconciler{
		Client:           fakeClient,
		NodeName:         request.Name,
		FRRStatus:        &fakeFRRStatus{lastReloadResult: "success", lastReloadRevision: "reload"},
		ConversionResult: conversion,
	}

	for _, revision := range []string{"A", "B", ""} {
		conversion.revision = revision
		result, err := reconciler.Reconcile(ctx, request)
		if err != nil {
			t.Fatal(err)
		}
		if result.RequeueAfter <= 0 || result.RequeueAfter > revisionProbeInterval {
			t.Fatalf("expected a bounded reload field probe, got %v", result)
		}
		if err := fakeClient.Get(ctx, request.NamespacedName, state); err != nil {
			t.Fatal(err)
		}
		if state.Status.LastConversionRevision != revision {
			t.Fatalf("conversion status %q, want %q", state.Status.LastConversionRevision, revision)
		}
		if _, found := state.Annotations[conversionRevisionAnnotation]; found {
			t.Fatalf("obsolete conversion annotation: %v", state.Annotations)
		}
		if state.Status.LastReloadRevision != "" || state.Annotations[reloadRevisionAnnotation] != "reload" {
			t.Fatalf("missing reload fallback: status=%+v annotations=%v", state.Status, state.Annotations)
		}

		previousUpdates, previousPatches := statusUpdates, patches
		if _, err := reconciler.Reconcile(ctx, request); err != nil {
			t.Fatal(err)
		}
		if statusUpdates != previousUpdates || patches != previousPatches {
			t.Fatal("unchanged reconcile wrote status or annotations")
		}
	}

	pruneReload = false
	reconciler.reloadProbeAt = time.Now().Add(-time.Second)
	result, err := reconciler.Reconcile(ctx, request)
	if err != nil {
		t.Fatal(err)
	}
	if result.RequeueAfter != 0 {
		t.Fatalf("unexpected capability probe after schema upgrade: %v", result)
	}
	if err := fakeClient.Get(ctx, request.NamespacedName, state); err != nil {
		t.Fatal(err)
	}
	if state.Status.LastReloadRevision != "reload" {
		t.Fatalf("status did not pick up the schema upgrade: %+v", state.Status)
	}
	if _, found := state.Annotations[reloadRevisionAnnotation]; found {
		t.Fatalf("obsolete reload annotation: %v", state.Annotations)
	}
}

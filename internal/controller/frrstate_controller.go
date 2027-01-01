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
	"reflect"
	"regexp"
	"time"

	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/source"

	"github.com/go-kit/log/level"
	frrk8sv1beta1 "github.com/metallb/frr-k8s/api/v1beta1"
	"github.com/metallb/frr-k8s/internal/frr"
	"github.com/metallb/frr-k8s/internal/logging"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// +kubebuilder:skip

var passwordRegex = regexp.MustCompile(`password.*`)

const (
	conversionRevisionAnnotation = "frrk8s.metallb.io/last-conversion-revision"
	reloadRevisionAnnotation     = "frrk8s.metallb.io/last-reload-revision"
	revisionProbeInterval        = 5 * time.Minute
)

// FRRStateReconciler reconciles the FRRStatus object.
type FRRStateReconciler struct {
	client.Client
	Scheme           *runtime.Scheme
	Update           chan event.GenericEvent
	NodeName         string
	FRRStatus        frr.StatusFetcher
	ConversionResult ConversionResultFetcher
	// The controller runs one reconcile at a time. Probe capabilities per field.
	conversionProbeAt time.Time
	reloadProbeAt     time.Time
}

type stateEvent struct {
	metav1.TypeMeta
	metav1.ObjectMeta
}

func (evt *stateEvent) DeepCopyObject() runtime.Object {
	res := new(stateEvent)
	res.Name = evt.Name
	res.Namespace = evt.Namespace
	return res
}

func NewStateEvent() event.GenericEvent {
	evt := stateEvent{}
	evt.Name = "stateUpdate"
	evt.Namespace = "metallbreload"
	return event.GenericEvent{Object: &evt}
}

type ConversionResultFetcher interface {
	ConversionStatus() (result, revision string)
}

// +kubebuilder:rbac:groups=frrk8s.metallb.io,resources=frrnodestates,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=frrk8s.metallb.io,resources=frrnodestates/status,verbs=get;update;patch
// +kubebuilder:rbac:groups="",resources=nodes,verbs=get;list;watch

func (r *FRRStateReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	l := logging.GetLogger()
	level.Info(l).Log("controller", "FRRStateReconciler", "start reconcile", req.String())
	defer level.Info(l).Log("controller", "FRRStateReconciler", "end reconcile", req.String())
	level.Debug(l).Log("controller", "FRRStateReconciler", "log level controller", "debug")

	state := &frrk8sv1beta1.FRRNodeState{}

	err := r.Get(ctx, types.NamespacedName{Name: r.NodeName}, state)
	if k8serrors.IsNotFound(err) {
		state.Name = r.NodeName
		err = r.Create(ctx, state)
	}
	if err != nil {
		level.Error(l).Log("controller", "FRRStateReconciler", "failed to get", err)
		return ctrl.Result{}, err
	}
	frrStatus := r.FRRStatus.GetStatus()
	conversion, revision := r.ConversionResult.ConversionStatus()

	newStatus := frrk8sv1beta1.FRRNodeStateStatus{
		RunningConfig:          cleanPasswords(frrStatus.Current),
		LastReloadResult:       cleanPasswords(frrStatus.LastReloadResult),
		LastConversionResult:   conversion,
		LastConversionRevision: revision,
		LastReloadRevision:     frrStatus.LastReloadRevision,
	}
	now := time.Now()
	comparison := newStatus
	if state.Status.LastConversionRevision == "" && now.Before(r.conversionProbeAt) {
		comparison.LastConversionRevision = ""
	}
	if state.Status.LastReloadRevision == "" && now.Before(r.reloadProbeAt) {
		comparison.LastReloadRevision = ""
	}
	statusChanged := !reflect.DeepEqual(state.Status, comparison)
	if statusChanged {
		state.Status = newStatus
		err = r.Client.Status().Update(ctx, state)
		if err != nil {
			level.Error(l).Log("controller", "FRRStateReconciler", "failed to update", err)
			return ctrl.Result{}, err
		}
		probedAt := time.Now()
		r.conversionProbeAt = nextRevisionProbe(r.conversionProbeAt, probedAt, revision, state.Status.LastConversionRevision)
		r.reloadProbeAt = nextRevisionProbe(r.reloadProbeAt, probedAt, frrStatus.LastReloadRevision, state.Status.LastReloadRevision)
	}
	if err := r.mirrorRevisions(ctx, state, revision, frrStatus.LastReloadRevision); err != nil {
		level.Error(l).Log("controller", "FRRStateReconciler", "failed to mirror revisions", err)
		return ctrl.Result{}, err
	}
	if statusChanged {
		level.Debug(l).Log("controller", "FRRStateReconciler", "updated nodestate", dumpResource(state))
	}

	var nextProbe time.Time
	if revision != "" && state.Status.LastConversionRevision == "" {
		nextProbe = r.conversionProbeAt
	}
	if frrStatus.LastReloadRevision != "" && state.Status.LastReloadRevision == "" &&
		(nextProbe.IsZero() || r.reloadProbeAt.Before(nextProbe)) {
		nextProbe = r.reloadProbeAt
	}
	if !nextProbe.IsZero() {
		return ctrl.Result{RequeueAfter: max(time.Until(nextProbe), time.Millisecond)}, nil
	}
	return ctrl.Result{}, nil
}

func nextRevisionProbe(previous, now time.Time, desired, persisted string) time.Time {
	if persisted != "" {
		return time.Time{}
	}
	if desired != "" {
		return now.Add(revisionProbeInterval)
	}
	// An empty write does not establish field support.
	return previous
}

// mirrorRevisions keeps the revision correlation available on clusters whose
// FRRNodeState CRD predates the revision status fields and prunes them.
func (r *FRRStateReconciler) mirrorRevisions(ctx context.Context, state *frrk8sv1beta1.FRRNodeState, conversion, reload string) error {
	wantConversion, wantReload := conversion, reload
	if state.Status.LastConversionRevision == conversion {
		wantConversion = ""
	}
	if state.Status.LastReloadRevision == reload {
		wantReload = ""
	}
	annotations := state.GetAnnotations()
	if annotations[conversionRevisionAnnotation] == wantConversion &&
		annotations[reloadRevisionAnnotation] == wantReload {
		return nil
	}
	patch := client.MergeFrom(state.DeepCopy())
	if state.Annotations == nil {
		state.Annotations = map[string]string{}
	}
	setAnnotation(state.Annotations, conversionRevisionAnnotation, wantConversion)
	setAnnotation(state.Annotations, reloadRevisionAnnotation, wantReload)
	return r.Client.Patch(ctx, state, patch)
}

func setAnnotation(annotations map[string]string, key, value string) {
	if value == "" {
		delete(annotations, key)
		return
	}
	annotations[key] = value
}

// SetupWithManager sets up the controller with the Manager.
func (r *FRRStateReconciler) SetupWithManager(mgr ctrl.Manager) error {
	p := predicate.NewPredicateFuncs(func(o client.Object) bool {
		state, ok := o.(*frrk8sv1beta1.FRRNodeState)
		if !ok {
			return true
		}
		if state.Name != r.NodeName {
			return false
		}
		return true
	})

	// Trigger initial reconcile event to create empty status
	go func() {
		r.Update <- NewStateEvent()
	}()

	return ctrl.NewControllerManagedBy(mgr).
		For(&frrk8sv1beta1.FRRNodeState{}).
		WatchesRawSource(source.Channel(r.Update, &handler.EnqueueRequestForObject{})).
		WithEventFilter(p).
		Complete(r)
}

func cleanPasswords(toClean string) string {
	cleaned := passwordRegex.ReplaceAllString(toClean, "password <retracted>")
	return cleaned
}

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
	"crypto/sha256"
	"fmt"
	"net"
	"slices"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	metav1validation "k8s.io/apimachinery/pkg/apis/meta/v1/validation"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation/field"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	"github.com/go-kit/log/level"
	frrk8sv1beta1 "github.com/metallb/frr-k8s/api/v1beta1"
	"github.com/metallb/frr-k8s/internal/frr"
	"github.com/metallb/frr-k8s/internal/logging"
)

const ConversionSuccess = "success"

const frrConfigurationReconcileName = "frrconfig"

// Validation only reads this path; reuse it across configurations.
var nodeSelectorPath = field.NewPath("nodeSelector")

// FRRConfigurationReconciler reconciles a FRRConfiguration object.
type FRRConfigurationReconciler struct {
	client.Client
	Scheme             *runtime.Scheme
	FRRHandler         frr.ConfigHandler
	NodeName           string
	Namespace          string
	ReloadStatus       func()
	conversionResult   string
	conversionRevision string
	conversionResMutex sync.Mutex
	selectorCache      selectorValidationCache
	conversionCacheMu  sync.Mutex
	conversionCache    *conversionCache
	AlwaysBlockCIDRS   []net.IPNet
	DefaultLogLevel    logging.Level

	// OVNScopedCacheEnabled turns on the default-off two-cache delivery
	// prototype. FallbackCache must be set when it is enabled.
	OVNScopedCacheEnabled bool
	FallbackCache         cache.Cache
	FallbackReader        client.Reader
	NodeLabelKey          string
	NodeLabelValue        string
	primaryListOnce       sync.Once
	fallbackListOnce      sync.Once
}

func (r *FRRConfigurationReconciler) ConversionStatus() (string, string) {
	r.conversionResMutex.Lock()
	defer r.conversionResMutex.Unlock()
	return r.conversionResult, r.conversionRevision
}

// conversionCacheForReconcile returns the per-reconciler conversion cache,
// creating it on first use. The cache is scoped to this reconciler because
// AlwaysBlockCIDRS is part of the conversion input but not the cache key.
func (r *FRRConfigurationReconciler) conversionCacheForReconcile() *conversionCache {
	r.conversionCacheMu.Lock()
	defer r.conversionCacheMu.Unlock()
	if r.conversionCache == nil {
		r.conversionCache = newConversionCache(conversionCacheSize)
	}
	return r.conversionCache
}

// Track the selected object revisions without hashing rendered passwords.
func inputRevision(configs []frrk8sv1beta1.FRRConfiguration) string {
	if !slices.ContainsFunc(configs, func(cfg frrk8sv1beta1.FRRConfiguration) bool {
		return cfg.Labels["k8s.ovn.org/route-advertisements-aggregate"] == "true"
	}) {
		return ""
	}
	versions := make([]string, 0, len(configs))
	for _, cfg := range configs {
		versions = append(versions, fmt.Sprintf("%s/%s %s %d", cfg.Namespace, cfg.Name, cfg.UID, cfg.Generation))
	}
	slices.Sort(versions)
	return fmt.Sprintf("%x", sha256.Sum256([]byte(strings.Join(versions, "\n"))))
}

// +kubebuilder:rbac:groups=frrk8s.metallb.io,resources=frrconfigurations,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=frrk8s.metallb.io,resources=frrconfigurations/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=frrk8s.metallb.io,resources=frrconfigurations/finalizers,verbs=update
// +kubebuilder:rbac:groups="",resources=nodes,verbs=get;list;watch
// +kubebuilder:rbac:groups="admissionregistration.k8s.io",resources=validatingwebhookconfigurations,verbs=get;list;watch
// +kubebuilder:rbac:groups="admissionregistration.k8s.io",resources=validatingwebhookconfigurations,resourceNames="frr-k8s-validating-webhook-configuration",verbs=update
// +kubebuilder:rbac:groups=frrk8s.metallb.io,resources=frrk8sconfigurations,verbs=get;list;watch

func (r *FRRConfigurationReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	l := logging.GetLogger()
	level.Info(l).Log("controller", "FRRConfigurationReconciler", "start reconcile", req.String())
	defer level.Info(l).Log("controller", "FRRConfigurationReconciler", "end reconcile", req.String())
	level.Debug(l).Log("controller", "FRRConfigurationReconciler", "log level controller", "debug")

	lastConversionResult, lastRevision := r.ConversionStatus()
	conversionResult := ConversionSuccess
	var revision string

	defer func() {
		r.conversionResMutex.Lock()
		r.conversionResult = conversionResult
		r.conversionRevision = revision
		r.conversionResMutex.Unlock()
		if conversionResult != lastConversionResult || revision != lastRevision {
			r.ReloadStatus()
		}
	}()

	updates.Inc()
	reconcileStart := time.Now()
	defer func() {
		frrConfigReconcileDuration.Observe(time.Since(reconcileStart).Seconds())
	}()

	configs := frrk8sv1beta1.FRRConfigurationList{}
	// Informer objects are treated as immutable. configsForNodeWithCache
	// returns read-only aliases of the small matching subset; conversion
	// clones cached routers before the cross-configuration merge.
	var err error
	configs.Items, err = r.listConfigs(ctx)
	if err != nil {
		conversionResult = fmt.Sprintf("failed: %v", err)
		return ctrl.Result{}, err
	}

	k8sDump := ""
	if l.GetLogLevel().IsAllOrDebug() {
		k8sDump = dumpK8sConfigs(configs)
	}
	level.Debug(l).Log("controller", "FRRConfigurationReconciler", "k8s config", k8sDump)

	// logLevel is used exclusively to set the FRR instance's log level. The log level for the controllers is
	// set via the FRRK8sConfiguration controller.
	logLevel, err := getLogLevel(ctx, r, r.Namespace, r.DefaultLogLevel)
	if err != nil {
		return ctrl.Result{}, err
	}
	level.Debug(l).Log("controller", "FRRConfigurationReconciler", "log level FRR", logLevel)

	if len(configs.Items) == 0 {
		r.selectorCache.clear()
		err := r.applyEmptyConfig(logLevel)
		if err != nil {
			updateErrors.Inc()
			configStale.Set(1)
			conversionResult = fmt.Sprintf("failed: %v", err)
		}
		return ctrl.Result{}, err
	}

	thisNode := &corev1.Node{}
	err = r.Get(ctx, types.NamespacedName{Name: r.NodeName}, thisNode)
	if err != nil {
		conversionResult = fmt.Sprintf("failed: %v", err)
		return ctrl.Result{}, err
	}

	cfgs, err := configsForNodeWithCache(configs.Items, thisNode.Labels, &r.selectorCache)
	if err != nil {
		updateErrors.Inc()
		configStale.Set(1)
		conversionResult = fmt.Sprintf("failed: %v", err)
		return ctrl.Result{}, err
	}

	revision = inputRevision(cfgs)
	secrets, err := r.getSecrets(ctx)
	if err != nil {
		conversionResult = fmt.Sprintf("failed: %v", err)
		return ctrl.Result{}, err
	}

	resources := ClusterResources{
		FRRConfigs:      cfgs,
		PasswordSecrets: secrets,
	}
	config, err := apiToFRRWithCache(resources, r.AlwaysBlockCIDRS, r.conversionCacheForReconcile())
	if err != nil {
		updateErrors.Inc()
		configStale.Set(1)
		level.Error(l).Log("controller", "FRRConfigurationReconciler", "failed to convert the config, error", err)
		conversionResult = fmt.Sprintf("failed: %v", err)
		return ctrl.Result{}, nil
	}

	frrDump := ""
	if l.GetLogLevel().IsAllOrDebug() {
		frrDump = dumpFRRConfig(config)
	}
	level.Debug(l).Log("controller", "FRRConfigurationReconciler", "frr config", frrDump)

	config.Loglevel = frr.LevelFrom(logLevel)
	config.InputRevision = revision
	if err := r.FRRHandler.ApplyConfig(config); err != nil {
		updateErrors.Inc()
		configStale.Set(1)
		conversionResult = fmt.Sprintf("failed: %v", err)
		level.Error(l).Log("controller", "FRRConfigurationReconciler", "failed to apply the config, error", err)
		return ctrl.Result{}, err
	}

	configLoaded.Set(1)
	configStale.Set(0)

	return ctrl.Result{}, nil
}

// applyEmptyConfig generates and applies an empty FRR configuration with the specified log level.
// This is called when no FRRConfiguration resources exist in the cluster, ensuring FRR is configured
// with a minimal valid configuration rather than leaving it in an undefined state. The function
// translates empty cluster resources to FRR configuration format, sets the provided log level,
// and applies the configuration via the FRR handler. Returns an error if applying the configuration
// fails. Panics if translating the empty configuration fails, as this indicates a critical bug.
func (r *FRRConfigurationReconciler) applyEmptyConfig(logLevel logging.Level) error {
	l := logging.GetLogger()
	config, err := apiToFRR(ClusterResources{}, []net.IPNet{})
	if err != nil {
		level.Error(l).Log("controller", "FRRConfigurationReconciler", "failed to translate the empty config, error", err)
		panic("failed to translate empty config")
	}
	config.Loglevel = frr.LevelFrom(logLevel)

	if err := r.FRRHandler.ApplyConfig(config); err != nil {
		level.Error(l).Log("controller", "FRRConfigurationReconciler", "failed to apply the empty config, error", err)
		return err
	}
	return nil
}

// configsForNode filters the given FRRConfigurations such that only the ones
// matching the given labels are returned. This also validates that the
// configuration objects have a valid nodeSelector. The result is deep-copied
// so callers may mutate it independently of cfgs.
func configsForNode(cfgs []frrk8sv1beta1.FRRConfiguration, nodeLabels map[string]string) ([]frrk8sv1beta1.FRRConfiguration, error) {
	return configsForNodeWithCacheAndCopy(cfgs, nodeLabels, nil, true)
}

// selectorValidationKey identifies one incarnation of a configuration. The
// UID distinguishes delete/recreate cycles that reuse a namespace/name.
type selectorValidationKey struct {
	namespace string
	name      string
	uid       types.UID
}

type selectorValidationEntry struct {
	generation int64
	epoch      uint64
	err        error
}

// selectorMatchKey identifies one immutable revision of a configuration for
// selector matching. Match results also depend on the node labels, so the
// cache is scoped to one node-label identity at a time (see
// selectorValidationCache.matchNodeLabels).
type selectorMatchKey struct {
	uid        types.UID
	generation int64
}

type selectorMatchEntry struct {
	epoch   uint64
	matched bool
	err     error
}

// selectorValidationCache memoizes nodeSelector validation and matching.
// Validation only depends on spec.nodeSelector, and the API server bumps
// Generation whenever the spec changes, so (UID, Generation) is a complete
// validation cache key. Match results additionally depend on the node labels;
// matchNodeLabels records the label identity the match entries were computed
// for and any change invalidates them.
//
// Only selectors with matchExpressions are memoized. The exact-label fast
// path in nodeSelectorMatches is a single map lookup, which is cheaper than
// hashing a UID key, so those selectors are always evaluated directly.
type selectorValidationCache struct {
	mu      sync.Mutex
	epoch   uint64
	entries map[selectorValidationKey]selectorValidationEntry

	matchEntries    map[selectorMatchKey]selectorMatchEntry
	matchNodeLabels string

	// validateFn and matchFn are overridable in tests to count calls.
	validateFn func(*metav1.LabelSelector) error
	matchFn    func(*metav1.LabelSelector, map[string]string) (bool, error)
	// disableMatchCache is a benchmark knob that keeps validation memoized
	// while forcing every selector to be matched on every pass.
	disableMatchCache bool
}

func (c *selectorValidationCache) validate(cfg *frrk8sv1beta1.FRRConfiguration) error {
	key := selectorValidationKey{namespace: cfg.Namespace, name: cfg.Name, uid: cfg.UID}
	if entry, ok := c.entries[key]; ok && entry.generation == cfg.Generation {
		entry.epoch = c.epoch
		c.entries[key] = entry
		return entry.err
	}

	validate := c.validateFn
	if validate == nil {
		validate = validateNodeSelector
	}
	err := validate(&cfg.Spec.NodeSelector)
	c.entries[key] = selectorValidationEntry{generation: cfg.Generation, epoch: c.epoch, err: err}
	return err
}

func (c *selectorValidationCache) match(cfg *frrk8sv1beta1.FRRConfiguration, nodeLabels map[string]string) (bool, error) {
	if c.disableMatchCache || cfg.UID == "" || cfg.Generation == 0 || len(cfg.Spec.NodeSelector.MatchExpressions) == 0 {
		return c.matchUncached(cfg, nodeLabels)
	}
	key := selectorMatchKey{uid: cfg.UID, generation: cfg.Generation}
	if entry, ok := c.matchEntries[key]; ok {
		entry.epoch = c.epoch
		c.matchEntries[key] = entry
		return entry.matched, entry.err
	}

	matched, err := c.matchUncached(cfg, nodeLabels)
	c.matchEntries[key] = selectorMatchEntry{epoch: c.epoch, matched: matched, err: err}
	return matched, err
}

func (c *selectorValidationCache) matchUncached(cfg *frrk8sv1beta1.FRRConfiguration, nodeLabels map[string]string) (bool, error) {
	match := c.matchFn
	if match == nil {
		match = nodeSelectorMatches
	}
	return match(&cfg.Spec.NodeSelector, nodeLabels)
}

func (c *selectorValidationCache) clear() {
	c.mu.Lock()
	defer c.mu.Unlock()
	clear(c.entries)
	clear(c.matchEntries)
	c.matchNodeLabels = ""
}

// configsForNodeWithCache is configsForNode with validation memoized across
// reconciles. A nil cache preserves the original validate-every-time behavior.
// The returned configurations alias cfgs and are read-only; the reconcile
// path relies on conversion never mutating its API inputs.
func configsForNodeWithCache(cfgs []frrk8sv1beta1.FRRConfiguration, nodeLabels map[string]string, cache *selectorValidationCache) ([]frrk8sv1beta1.FRRConfiguration, error) {
	return configsForNodeWithCacheAndCopy(cfgs, nodeLabels, cache, false)
}

func configsForNodeWithCacheAndCopy(cfgs []frrk8sv1beta1.FRRConfiguration, nodeLabels map[string]string, cache *selectorValidationCache, copyMatches bool) ([]frrk8sv1beta1.FRRConfiguration, error) {
	if cache == nil {
		return filterConfigsForNode(cfgs, nodeLabels, nil, nil, copyMatches)
	}

	cache.mu.Lock()
	defer cache.mu.Unlock()
	if cache.entries == nil {
		cache.entries = make(map[selectorValidationKey]selectorValidationEntry, len(cfgs))
	}
	if cache.matchEntries == nil {
		cache.matchEntries = make(map[selectorMatchKey]selectorMatchEntry, len(cfgs))
	}
	nodeLabelIdentity := labels.Set(nodeLabels).String()
	if cache.matchNodeLabels != nodeLabelIdentity {
		// Match results are only valid for the node labels they were
		// computed against. The reconciler watches one node, so this
		// changes rarely; drop the whole match set instead of keying
		// every entry by the full label string.
		clear(cache.matchEntries)
		cache.matchNodeLabels = nodeLabelIdentity
	}
	cache.epoch++

	valid, err := filterConfigsForNode(cfgs, nodeLabels, cache.validate, cache.match, copyMatches)
	if err != nil {
		// Keep the previous entries: an invalid configuration must not force
		// revalidation of every unchanged configuration on the next retry.
		return nil, err
	}
	// A successful pass touches every live entry, so entries can only be
	// stale when the cache holds more keys than the current list.
	if len(cache.entries) > len(cfgs) {
		for key, entry := range cache.entries {
			if entry.epoch != cache.epoch {
				delete(cache.entries, key)
			}
		}
	}
	if len(cache.matchEntries) > len(cfgs) {
		for key, entry := range cache.matchEntries {
			if entry.epoch != cache.epoch {
				delete(cache.matchEntries, key)
			}
		}
	}
	return valid, nil
}

func filterConfigsForNode(cfgs []frrk8sv1beta1.FRRConfiguration, nodeLabels map[string]string, validate func(*frrk8sv1beta1.FRRConfiguration) error, match func(*frrk8sv1beta1.FRRConfiguration, map[string]string) (bool, error), copyMatches bool) ([]frrk8sv1beta1.FRRConfiguration, error) {
	valid := []frrk8sv1beta1.FRRConfiguration{}
	for i := range cfgs {
		cfg := &cfgs[i]
		var err error
		if validate != nil {
			err = validate(cfg)
		} else {
			err = validateNodeSelector(&cfg.Spec.NodeSelector)
		}
		if err != nil {
			return nil, fmt.Errorf("could not parse nodeSelector for FRRConfiguration %s/%s, err: %w", cfg.Namespace, cfg.Name, err)
		}
		var matches bool
		if match != nil {
			matches, err = match(cfg, nodeLabels)
		} else {
			matches, err = nodeSelectorMatches(&cfg.Spec.NodeSelector, nodeLabels)
		}
		if err != nil {
			return nil, fmt.Errorf("could not parse nodeSelector for FRRConfiguration %s/%s, err: %w", cfg.Namespace, cfg.Name, err)
		}
		if !matches {
			continue
		}
		if copyMatches {
			valid = append(valid, *cfg.DeepCopy())
			continue
		}
		valid = append(valid, *cfg)
	}

	return valid, nil
}

// validateNodeSelector checks the full selector, including expressions on configurations
// whose exact labels do not match this node.
func validateNodeSelector(selector *metav1.LabelSelector) error {
	return metav1validation.ValidateLabelSelector(selector,
		metav1validation.LabelSelectorValidationOptions{}, nodeSelectorPath).ToAggregate()
}

// nodeSelectorMatches checks exact labels before building a selector for expressions.
// The caller must validate the selector before using this fast path.
func nodeSelectorMatches(selector *metav1.LabelSelector, nodeLabels map[string]string) (bool, error) {
	for key, value := range selector.MatchLabels {
		actual, exists := nodeLabels[key]
		if !exists || actual != value {
			return false, nil
		}
	}
	if len(selector.MatchExpressions) == 0 {
		return true, nil
	}
	parsed, err := metav1.LabelSelectorAsSelector(selector)
	if err != nil {
		return false, err
	}
	return parsed.Matches(labels.Set(nodeLabels)), nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *FRRConfigurationReconciler) SetupWithManager(mgr ctrl.Manager) error {
	p := predicate.Funcs{
		UpdateFunc: func(e event.UpdateEvent) bool {
			return filterNodeEvent(e, r.NodeName)
		},
	}

	controllerBuilder := ctrl.NewControllerManagedBy(mgr).
		Watches(&frrk8sv1beta1.FRRConfiguration{},
			// The controller is level driven, so we squash all the frrconfiguration changes to a single key.
			// By doing this, the controller will throttle when there are a large amount of configurations generated
			// at the same time.
			handler.EnqueueRequestsFromMapFunc(reconcileRequestForFRRConfiguration),
			builder.WithPredicates(frrConfigWatchPredicate("primary")),
		).
		For(&corev1.Node{}).
		// Secret changes rebuild the same full configuration. Sharing the key
		// coalesces bursts (including relists) instead of reconciling once per Secret.
		Watches(&corev1.Secret{}, handler.EnqueueRequestsFromMapFunc(reconcileRequestForFRRConfiguration)).
		Watches(&frrk8sv1beta1.FRRK8sConfiguration{}, &handler.EnqueueRequestForObject{}).
		WithEventFilter(p)

	if r.OVNScopedCacheEnabled {
		if r.FallbackCache == nil {
			return fmt.Errorf("OVN-scoped FRRConfiguration cache is enabled without a fallback cache")
		}
		controllerBuilder = controllerBuilder.WatchesRawSource(source.Kind(r.FallbackCache,
			&frrk8sv1beta1.FRRConfiguration{},
			handler.TypedEnqueueRequestsFromMapFunc(func(ctx context.Context, cfg *frrk8sv1beta1.FRRConfiguration) []reconcile.Request {
				return reconcileRequestForFRRConfiguration(ctx, cfg)
			}),
			frrConfigWatchTypedPredicate[*frrk8sv1beta1.FRRConfiguration]("fallback")))
	}

	return controllerBuilder.Complete(r)
}

// frrConfigWatchPredicate counts watch events by cache source without
// filtering them. WatchesRawSource ignores the controller-wide event filter,
// so the fallback source receives its predicate directly.
func frrConfigWatchPredicate(source string) predicate.Predicate {
	return frrConfigWatchTypedPredicate[client.Object](source)
}

func frrConfigWatchTypedPredicate[T client.Object](source string) predicate.TypedPredicate[T] {
	return predicate.TypedFuncs[T]{
		CreateFunc: func(e event.TypedCreateEvent[T]) bool {
			frrConfigWatchEvents.WithLabelValues(source, "create").Inc()
			return true
		},
		UpdateFunc: func(e event.TypedUpdateEvent[T]) bool {
			frrConfigWatchEvents.WithLabelValues(source, "update").Inc()
			return true
		},
		DeleteFunc: func(e event.TypedDeleteEvent[T]) bool {
			frrConfigWatchEvents.WithLabelValues(source, "delete").Inc()
			return true
		},
		GenericFunc: func(e event.TypedGenericEvent[T]) bool {
			frrConfigWatchEvents.WithLabelValues(source, "generic").Inc()
			return true
		},
	}
}

// reconcileRequestForFRRConfiguration maps configuration and Secret events to one
// request per namespace; the reconciler reads all configuration and Secret objects.
func reconcileRequestForFRRConfiguration(_ context.Context, obj client.Object) []reconcile.Request {
	return []reconcile.Request{
		{NamespacedName: types.NamespacedName{
			Name:      frrConfigurationReconcileName,
			Namespace: obj.GetNamespace(),
		}},
	}
}

func (r *FRRConfigurationReconciler) getSecrets(ctx context.Context) (map[string]corev1.Secret, error) {
	var secrets corev1.SecretList
	l := logging.GetLogger()
	err := r.List(ctx, &secrets, client.InNamespace(r.Namespace))
	if k8serrors.IsNotFound(err) {
		return map[string]corev1.Secret{}, nil
	}
	if err != nil {
		level.Error(l).Log("controller", "FRRConfigurationReconciler", "error", "failed to get secrets", "error", err)
		return nil, err
	}
	secretsMap := make(map[string]corev1.Secret)
	for _, secret := range secrets.Items {
		secretsMap[secret.Name] = secret
	}
	return secretsMap, nil
}

func filterNodeEvent(e event.UpdateEvent, thisNode string) bool {
	newNodeObj, ok := e.ObjectNew.(*corev1.Node)
	if !ok {
		return true
	}

	oldNodeObj, ok := e.ObjectOld.(*corev1.Node)
	if !ok {
		return true
	}

	// Node updates do not change its name, we have this just in case
	if oldNodeObj.Name != newNodeObj.Name {
		return true
	}

	// Ignoring event if it's not for our node
	if newNodeObj.Name != thisNode {
		return false
	}

	// Ignoring event if it didn't change the node's labels
	if labels.Equals(labels.Set(oldNodeObj.Labels), labels.Set(newNodeObj.Labels)) {
		return false
	}

	return true
}

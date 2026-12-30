/*
Copyright 2025 The Kubernetes Authors.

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

package clusterinventoryapi

import (
	"context"
	"fmt"
	"reflect"
	"sync"
	"time"

	"github.com/go-logr/logr"
	clusterinventoryv1alpha2 "sigs.k8s.io/cluster-inventory-api/apis/v1alpha2"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"

	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/cluster"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	mcmanager "sigs.k8s.io/multicluster-runtime/pkg/manager"
	"sigs.k8s.io/multicluster-runtime/pkg/multicluster"
	"sigs.k8s.io/multicluster-runtime/providers/cluster-inventory-api/kubeconfigstrategy"
)

var _ multicluster.Provider = &Provider{}

// Options are the options for the Cluster Inventory API Provider.
type Options struct {
	// ClusterOptions are the options passed to the cluster constructor.
	ClusterOptions []cluster.Option

	// KubeconfigStrategyOption specifies options for kubeconfig strategy
	KubeconfigStrategyOption kubeconfigstrategy.Option

	// NewCluster is a function that creates a new cluster from a rest.Config.
	// The cluster will be started by the provider.
	NewCluster func(ctx context.Context, clp *clusterinventoryv1alpha2.ClusterProfile, cfg *rest.Config, opts ...cluster.Option) (cluster.Cluster, error)

	// IsReady is a function that determines if a cluster is ready.
	// If not provided, a default readiness check is used which checks for the
	// ControlPlaneHealthy condition on the ClusterProfile.
	IsReady func(ctx context.Context, clp *clusterinventoryv1alpha2.ClusterProfile) bool

	// Logger is the logger that should be used by this provider.
	// If none is set, it defaults to the log.Log global logger.
	Logger logr.Logger
}

type index struct {
	object       client.Object
	field        string
	extractValue client.IndexerFunc
}

// Provider is a cluster Provider that works with Cluster Inventory API.
type Provider struct {
	opts   Options
	log    logr.Logger
	client client.Client

	strategy kubeconfigstrategy.Interface

	lock       sync.RWMutex
	mcMgr      mcmanager.Manager
	clusters   map[multicluster.ClusterName]cluster.Cluster
	cancelFns  map[multicluster.ClusterName]context.CancelFunc
	kubeconfig map[multicluster.ClusterName]*rest.Config
	indexers   []index
}

func setDefaults(opts *Options) {
	if opts.NewCluster == nil {
		opts.NewCluster = func(ctx context.Context, clp *clusterinventoryv1alpha2.ClusterProfile, cfg *rest.Config, opts ...cluster.Option) (cluster.Cluster, error) {
			return cluster.New(cfg, opts...)
		}
	}
	if opts.IsReady == nil {
		opts.IsReady = func(ctx context.Context, clp *clusterinventoryv1alpha2.ClusterProfile) bool {
			controlPlaneHealthyCondition := meta.FindStatusCondition(clp.Status.Conditions, clusterinventoryv1alpha2.ClusterConditionControlPlaneHealthy)
			return controlPlaneHealthyCondition != nil && controlPlaneHealthyCondition.Status == metav1.ConditionTrue
		}
	}
}

// New creates a new Cluster Inventory API cluster Provider.
// You must call SetupWithManager to set up the provider with the manager.
func New(opts Options) (*Provider, error) {
	logger := opts.Logger
	if logger.GetSink() == nil {
		logger = log.Log
	}
	logger = logger.WithName("cluster-inventory-api-cluster-provider")
	ctx := log.IntoContext(context.Background(), logger)
	strategy, err := kubeconfigstrategy.New(ctx, opts.KubeconfigStrategyOption)
	if err != nil {
		return nil, fmt.Errorf("failed to create kubeconfig strategy: %w", err)
	}
	p := &Provider{
		opts:       opts,
		log:        logger,
		clusters:   map[multicluster.ClusterName]cluster.Cluster{},
		cancelFns:  map[multicluster.ClusterName]context.CancelFunc{},
		kubeconfig: map[multicluster.ClusterName]*rest.Config{},
		strategy:   strategy,
	}
	setDefaults(&p.opts)
	return p, nil
}

// SetupWithManager sets up the provider with the manager.
func (p *Provider) SetupWithManager(mgr mcmanager.Manager) error {
	if mgr == nil {
		return fmt.Errorf("manager is nil")
	}
	p.mcMgr = mgr

	// Get the local manager from the multi-cluster manager.
	localMgr := mgr.GetLocalManager()
	if localMgr == nil {
		return fmt.Errorf("local manager is nil")
	}
	p.client = localMgr.GetClient()

	// Create a controller builder
	controllerBuilder := builder.ControllerManagedBy(localMgr).
		For(&clusterinventoryv1alpha2.ClusterProfile{}).
		WithOptions(controller.Options{MaxConcurrentReconciles: 1}) // no parallelism.

	// Apply any custom watches provided by the user
	for _, customWatch := range p.strategy.CustomWatches() {
		controllerBuilder.Watches(
			customWatch.Object,
			customWatch.EventHandler,
			customWatch.Opts...,
		)
	}

	// Complete the controller setup
	if err := controllerBuilder.Complete(p); err != nil {
		return fmt.Errorf("failed to create controller: %w", err)
	}

	return nil
}

// Get returns the cluster with the given name, if it is known.
func (p *Provider) Get(_ context.Context, clusterName multicluster.ClusterName) (cluster.Cluster, error) {
	p.lock.RLock()
	defer p.lock.RUnlock()
	if cl, ok := p.clusters[clusterName]; ok {
		return cl, nil
	}

	return nil, multicluster.ErrClusterNotFound
}

// Reconcile is the reconcile loop for the Cluster Inventory API cluster Provider.
func (p *Provider) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	key := multicluster.ClusterName(req.NamespacedName.String())

	log := p.log.WithValues("clusterprofile", key)
	log.Info("Reconciling ClusterProfile")

	// get the cluster
	clp := &clusterinventoryv1alpha2.ClusterProfile{}
	if err := p.client.Get(ctx, req.NamespacedName, clp); err != nil {
		if apierrors.IsNotFound(err) {
			log.Error(err, "failed to get cluster profile")

			p.lock.Lock()
			cancel := p.cancelFns[key]
			delete(p.clusters, key)
			delete(p.cancelFns, key)
			delete(p.kubeconfig, key)
			p.lock.Unlock()
			if cancel != nil {
				cancel()
			}

			return reconcile.Result{}, nil
		}

		return reconcile.Result{}, fmt.Errorf("failed to get ClusterProfile %s: %w", key, err)
	}
	log.V(3).Info("Found ClusterProfile")

	// Snapshot the manager under the lock; it can only be set once by
	// SetupWithManager, before reconciles start.
	p.lock.RLock()
	mcMgr := p.mcMgr
	p.lock.RUnlock()

	// provider already started?
	if mcMgr == nil {
		log.V(3).Info("Provider not started yet, requeuing")
		return reconcile.Result{RequeueAfter: time.Second * 2}, nil
	}

	// ready?
	if !p.opts.IsReady(ctx, clp) {
		log.Info("ClusterProfile is not healthy yet, requeuing")
		return reconcile.Result{RequeueAfter: time.Second * 10}, nil
	}

	// get kubeconfig
	cfg, err := p.strategy.GetKubeConfig(ctx, p.client, clp)
	if err != nil {
		log.Error(err, "Failed to get kubeconfig for ClusterProfile")
		return reconcile.Result{}, fmt.Errorf("failed to get kubeconfig for ClusterProfile=%s: %w", key, err)
	}

	// already engaged and kubeconfig is not changed?
	var staleCancel context.CancelFunc
	p.lock.Lock()
	if _, ok := p.clusters[key]; ok {
		if p.kubeconfig[key] != nil && reflect.DeepEqual(p.kubeconfig[key], cfg) {
			p.lock.Unlock()
			log.Info("ClusterProfile already engaged and kubeconfig is unchanged, skipping")
			return reconcile.Result{}, nil
		}

		log.Info("ClusterProfile already engaged but kubeconfig is changed, re-engaging the ClusterProfile")
		// disengage existing cluster first if it exists.
		staleCancel = p.cancelFns[key]
		delete(p.clusters, key)
		delete(p.cancelFns, key)
		delete(p.kubeconfig, key)
	}
	// Snapshot the indexers registered so far; IndexField appends under the
	// lock, so this snapshot is a prefix of p.indexers. Any indexer appended
	// after this point is picked up by the rechecks before and after Engage.
	indexers := append([]index(nil), p.indexers...)
	p.lock.Unlock()
	if staleCancel != nil {
		log.V(3).Info("Cancelling existing context for ClusterProfile")
		staleCancel()
	}

	// create cluster.
	cl, err := p.opts.NewCluster(ctx, clp, cfg, p.opts.ClusterOptions...)
	if err != nil {
		log.Error(err, "Failed to create cluster for ClusterProfile")
		return reconcile.Result{}, fmt.Errorf("failed to create cluster for ClusterProfile=%s: %w", key, err)
	}
	applied := 0
	for _, idx := range indexers {
		if err := cl.GetCache().IndexField(ctx, idx.object, idx.field, idx.extractValue); err != nil {
			return reconcile.Result{}, fmt.Errorf("failed to index field %q for %s=%s: %w", idx.field, idx.object.GetObjectKind().GroupVersionKind().String(), key, err)
		}
		applied++
	}
	clusterCtx, cancel := context.WithCancel(ctx)
	go func() {
		if err := cl.Start(clusterCtx); err != nil {
			log.Error(err, "failed to start cluster for ClusterProfile")
			return
		}
	}()
	if !cl.GetCache().WaitForCacheSync(ctx) {
		cancel()
		log.Error(nil, "failed to sync cache for ClusterProfile")
		return reconcile.Result{}, fmt.Errorf("failed to sync cache for ClusterProfile=%s", key)
	}

	// Apply the indexers registered during setup before Engage, so the
	// cluster is engaged with them in place. The locked observation that
	// none is pending is the pre-Engage boundary.
	for {
		pending := p.pendingIndexers(applied)
		if len(pending) == 0 {
			break
		}
		if err := applyIndexers(ctx, cl, key, pending); err != nil {
			cancel()
			log.Error(err, "failed to index field for ClusterProfile")
			return reconcile.Result{}, err
		}
		applied += len(pending)
	}

	// engage manager. The cluster is not visible through Get yet, and
	// p.lock is not held.
	if err := mcMgr.Engage(clusterCtx, key, cl); err != nil {
		cancel()
		log.Error(err, "failed to engage manager for ClusterProfile")
		return reconcile.Result{}, err
	}
	log.Info("Cluster engaged manager for ClusterProfile")

	// Publish the engaged cluster once every indexer registered so far has
	// been applied to it, catching up on those registered after the
	// pre-Engage boundary, including while Engage was running. IndexField
	// appends under p.lock and, in the same critical section, snapshots
	// p.clusters to apply to. So relative to the publish below, an indexer
	// is either applied here before the cluster is visible (hence before
	// IndexField can see it), or registered after publish and applied by
	// IndexField itself: none is missed and, as applied only ever advances
	// along p.indexers, none is applied twice.
	for {
		pending := p.publishIfIndexed(key, cl, cancel, cfg, applied)
		if len(pending) == 0 {
			break
		}
		if err := applyIndexers(ctx, cl, key, pending); err != nil {
			cancel()
			log.Error(err, "failed to index field for ClusterProfile")
			return reconcile.Result{}, err
		}
		applied += len(pending)
	}

	log.Info("Added new cluster for ClusterProfile")
	return reconcile.Result{}, nil
}

// applyIndexers applies the given indexers to the cluster's cache. It must
// be called without holding p.lock.
func applyIndexers(ctx context.Context, cl cluster.Cluster, key multicluster.ClusterName, indexers []index) error {
	for _, idx := range indexers {
		if err := cl.GetCache().IndexField(ctx, idx.object, idx.field, idx.extractValue); err != nil {
			return fmt.Errorf("failed to index field %q for %s=%s: %w", idx.field, idx.object.GetObjectKind().GroupVersionKind().String(), key, err)
		}
	}
	return nil
}

// pendingIndexers returns a snapshot of the indexers registered after the
// first applied entries of p.indexers.
func (p *Provider) pendingIndexers(applied int) []index {
	p.lock.RLock()
	defer p.lock.RUnlock()

	return append([]index(nil), p.indexers[applied:]...)
}

// publishIfIndexed makes the cluster visible to Get if the first applied
// entries of p.indexers are all there is, and returns nil. Otherwise it
// publishes nothing and returns the indexers that still have to be applied.
// The check and the map writes share one critical section, so no indexer can
// be registered between them. The caller applies the returned indexers
// without holding p.lock.
func (p *Provider) publishIfIndexed(key multicluster.ClusterName, cl cluster.Cluster, cancel context.CancelFunc, cfg *rest.Config, applied int) []index {
	p.lock.Lock()
	defer p.lock.Unlock()

	if len(p.indexers) > applied {
		return append([]index(nil), p.indexers[applied:]...)
	}
	p.clusters[key] = cl
	p.cancelFns[key] = cancel
	p.kubeconfig[key] = cfg
	return nil
}

// IndexField indexes a field on all clusters, existing and future.
func (p *Provider) IndexField(ctx context.Context, obj client.Object, field string, extractValue client.IndexerFunc) error {
	// Save for future clusters and snapshot the existing ones under the lock,
	// then release it: applying the index is a blocking cache call and must
	// not run while holding the provider lock. Clusters published after the
	// snapshot pick the indexer up from p.indexers during their own setup.
	p.lock.Lock()
	p.indexers = append(p.indexers, index{
		object:       obj,
		field:        field,
		extractValue: extractValue,
	})
	existing := make(map[multicluster.ClusterName]cluster.Cluster, len(p.clusters))
	for name, cl := range p.clusters {
		existing[name] = cl
	}
	p.lock.Unlock()

	// apply to existing clusters.
	for clusterProfileName, cl := range existing {
		if err := cl.GetCache().IndexField(ctx, obj, field, extractValue); err != nil {
			p.log.Error(err, "Failed to index field on existing cluster", "field", field, "clusterprofile", clusterProfileName)
			return fmt.Errorf("failed to index field %q on ClusterProfile %q: %w", field, clusterProfileName, err)
		}
	}

	return nil
}

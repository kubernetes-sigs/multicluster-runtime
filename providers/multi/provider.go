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

package multi

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/go-logr/logr"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/cluster"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"sigs.k8s.io/multicluster-runtime/pkg/multicluster"
)

var _ multicluster.Provider = &Provider{}

// Options defines the options for the provider.
type Options struct {
	// Separator is the string is used when concatenating a provider
	// name and a cluster name.
	// Default: "#"
	// Example: "provider1#clusterA"
	Separator string
	// ChannelSize is the size of the internal channel used to
	// notify the provider to start newly added providers. Shouldn't
	// generally be needed unless many providers are added before
	// starting the manager and/or the multi provider.
	// Default: 10
	ChannelSize int
	// LoggerSuffix is an optional suffix to add to the logger name.
	// This can be useful to distinguish multiple multi providers
	// in the logs.
	// Default: ""
	LoggerSuffix string
	// Logger is the logger that should be used by this provider.
	// If none is set, it defaults to the log.Log global logger.
	Logger logr.Logger
}

// Provider is a multicluster.Provider that manages multiple providers.
type Provider struct {
	opts Options

	log logr.Logger

	once            sync.Once
	lock            sync.RWMutex
	indexers        []index
	providerNameCh  chan string
	providers       map[string]multicluster.Provider
	providersCancel map[string]context.CancelFunc
}

type index struct {
	Object    client.Object
	Field     string
	Extractor client.IndexerFunc
}

// New returns a new instance of the provider with the given options.
func New(opts Options) *Provider {
	p := new(Provider)

	p.opts = opts
	if p.opts.Separator == "" {
		p.opts.Separator = "#"
	}
	if p.opts.ChannelSize <= 0 {
		p.opts.ChannelSize = 10
	}

	logger := opts.Logger
	if logger.GetSink() == nil {
		logger = log.Log
	}
	loggerName := "multi-provider"
	if p.opts.LoggerSuffix != "" {
		loggerName += "-" + p.opts.LoggerSuffix
	}
	p.log = logger.WithName(loggerName)

	p.indexers = make([]index, 0)
	p.providers = make(map[string]multicluster.Provider)
	p.providersCancel = make(map[string]context.CancelFunc)

	return p
}

// Start runs the provider. It runs all providers that implement
// multicluster.ProviderRunnable, even those added after Start() has
// been called.
func (p *Provider) Start(ctx context.Context, aware multicluster.Aware) error {
	p.once.Do(func() {
		p.start(ctx, aware)
	})
	return nil
}

func (p *Provider) start(ctx context.Context, aware multicluster.Aware) {
	p.log.Info("starting multi provider")

	p.lock.Lock()
	p.providerNameCh = make(chan string, p.opts.ChannelSize)
	providerNames := slices.Collect(maps.Keys(p.providers))
	p.lock.Unlock()

	for _, providerName := range providerNames {
		p.startProvider(ctx, providerName, aware)
	}

	for {
		select {
		case <-ctx.Done():
			return
		case providerName := <-p.providerNameCh:
			p.startProvider(ctx, providerName, aware)
		}
	}
}

func (p *Provider) startProvider(ctx context.Context, providerName string, aware multicluster.Aware) {
	p.log.Info("starting provider", "providerName", providerName)

	p.lock.RLock()
	provider, ok := p.providers[providerName]
	p.lock.RUnlock()
	if !ok {
		p.log.Error(nil, "provider not found", "providerName", providerName)
		return
	}

	p.lock.RLock()
	for _, indexer := range p.indexers {
		if err := provider.IndexField(ctx, indexer.Object, indexer.Field, indexer.Extractor); err != nil {
			p.log.Error(err, "failed to apply indexer to provider", "providerName", providerName, "object", fmt.Sprintf("%T", indexer.Object), "field", indexer.Field)
		}
	}
	p.lock.RUnlock()

	runnable, ok := provider.(multicluster.ProviderRunnable)
	if !ok {
		p.log.Info("provider is not runnable, not starting", "providerName", providerName)
		return
	}

	ctx, cancel := context.WithCancel(ctx)

	wrappedAware := &wrappedAware{
		Aware:        aware,
		providerName: providerName,
		sep:          p.opts.Separator,
	}

	p.lock.Lock()
	if _, ok := p.providersCancel[providerName]; ok {
		// This is a failsafe. It should never happen but on the off
		// change that it somehow does the provider shouldn't be started
		// twice.
		cancel()
		p.log.Error(nil, "provider already started, not starting again", "providerName", providerName)
		p.lock.Unlock()
		return
	}
	p.providersCancel[providerName] = cancel
	p.lock.Unlock()

	go func() {
		defer p.RemoveProvider(providerName)
		if err := runnable.Start(ctx, wrappedAware); err != nil {
			p.log.Error(err, "error in provider", "providerName", providerName)
		}
	}()
}

func (p *Provider) splitClusterName(clusterName multicluster.ClusterName) (string, multicluster.ClusterName) {
	parts := strings.SplitN(clusterName.String(), p.opts.Separator, 2)
	if len(parts) < 2 {
		return "", clusterName
	}
	return parts[0], multicluster.ClusterName(parts[1])
}

// ProviderNames returns the sorted list of prefixes for the
// registered providers.
func (p *Provider) ProviderNames() []string {
	p.lock.RLock()
	defer p.lock.RUnlock()
	return slices.Sorted(maps.Keys(p.providers))
}

// GetProvider returns the provider for the given provider name.
func (p *Provider) GetProvider(providerName string) (multicluster.Provider, bool) {
	p.lock.RLock()
	defer p.lock.RUnlock()
	provider, ok := p.providers[providerName]
	return provider, ok
}

// AddProvider adds a new provider with the given provider name.
//
// The startFunc is called to start the provider - starting the provider
// outside of startFunc is an error and will result in undefined
// behaviour.
// startFunc should block for as long as the provider is running,
// If startFunc returns an error the provider is removed and the error
// is returned.
func (p *Provider) AddProvider(providerName string, provider multicluster.Provider) error {
	p.lock.Lock()

	_, ok := p.providers[providerName]
	if ok {
		p.lock.Unlock()
		return fmt.Errorf("provider already exists for provider name %q", providerName)
	}

	p.log.Info("adding provider", "providerName", providerName)

	p.providers[providerName] = provider
	providerNameCh := p.providerNameCh
	p.lock.Unlock()

	// Notify outside the lock. The consumer calls startProvider, which
	// takes the read lock, so sending while holding the write lock
	// deadlocks once the channel buffer fills up.
	if providerNameCh != nil {
		providerNameCh <- providerName
	}

	return nil
}

// RemoveProvider removes a provider from the manager and cancels its
// context.
//
// Warning: This can lead to dangling clusters if the provider is not
// using the context it is started with to engage the clusters it
// manages.
func (p *Provider) RemoveProvider(providerName string) {
	p.lock.Lock()
	defer p.lock.Unlock()

	if cancel, ok := p.providersCancel[providerName]; ok {
		cancel()
		delete(p.providersCancel, providerName)
	}

	if _, ok := p.providers[providerName]; !ok {
		p.log.Info("provider not found when removing", "providerName", providerName)
	}
	delete(p.providers, providerName)
}

// Get returns a cluster by name.
func (p *Provider) Get(ctx context.Context, input multicluster.ClusterName) (cluster.Cluster, error) {
	providerName, clusterName := p.splitClusterName(input)
	log := p.log.WithValues("providerName", providerName, "clusterName", clusterName)
	log.V(1).Info("getting cluster")

	p.lock.RLock()
	provider, ok := p.providers[providerName]
	p.lock.RUnlock()

	if !ok {
		log.Error(multicluster.ErrClusterNotFound, "provider not found")
		return nil, fmt.Errorf("provider not found %q (%q): %w", providerName, input, multicluster.ErrClusterNotFound)
	}

	return provider.Get(ctx, clusterName)
}

// IndexField indexes a field  on all providers and clusters and returns
// the aggregated errors.
func (p *Provider) IndexField(ctx context.Context, obj client.Object, field string, extractValue client.IndexerFunc) error {
	p.lock.Lock()
	defer p.lock.Unlock()
	p.indexers = append(p.indexers, index{
		Object:    obj,
		Field:     field,
		Extractor: extractValue,
	})
	// Exit early if the multi provider isn't running.
	// If it isn't running the indexes are applied to every provider and
	// then again when the multi provider is started (which starts each
	// runnable provider).
	if p.providerNameCh == nil {
		return nil
	}
	var errs error
	for providerName, provider := range p.providers {
		if err := provider.IndexField(ctx, obj, field, extractValue); err != nil {
			errs = errors.Join(
				errs,
				fmt.Errorf("failed to index field %q on provider %q: %w", field, providerName, err),
			)
		}
	}
	return errs
}

/*
Copyright 2026 The Kubernetes Authors.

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

package namespace

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	toolscache "k8s.io/client-go/tools/cache"

	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/cluster"

	"sigs.k8s.io/multicluster-runtime/pkg/multicluster"
)

type handlerCapturingInformer struct {
	cache.Informer
	handlers chan toolscache.ResourceEventHandler
}

func (i *handlerCapturingInformer) AddEventHandler(h toolscache.ResourceEventHandler) (toolscache.ResourceEventHandlerRegistration, error) {
	i.handlers <- h
	return nil, nil
}

type informerCache struct {
	cache.Cache
	informer cache.Informer
}

func (c *informerCache) GetInformer(context.Context, client.Object, ...cache.InformerGetOption) (cache.Informer, error) {
	return c.informer, nil
}

type cacheOnlyCluster struct {
	cluster.Cluster
	cache cache.Cache
}

func (c *cacheOnlyCluster) GetCache() cache.Cache {
	return c.cache
}

type recordingAware struct {
	engaged map[multicluster.ClusterName]context.Context
}

func (a *recordingAware) Engage(ctx context.Context, name multicluster.ClusterName, _ cluster.Cluster) error {
	a.engaged[name] = ctx
	return nil
}

func TestProviderRemovesClusterOnTombstone(t *testing.T) {
	informer := &handlerCapturingInformer{handlers: make(chan toolscache.ResourceEventHandler, 1)}
	p := New(&cacheOnlyCluster{cache: &informerCache{informer: informer}})
	aware := &recordingAware{engaged: map[multicluster.ClusterName]context.Context{}}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		_ = p.Start(ctx, aware)
	}()
	handler := <-informer.handlers

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "team-a"}}
	handler.OnAdd(ns, false)
	if _, err := p.Get(ctx, "team-a"); err != nil {
		t.Fatalf("Get() after the namespace was added = %v", err)
	}

	handler.OnDelete(toolscache.DeletedFinalStateUnknown{Key: "team-a", Obj: ns})
	if _, err := p.Get(ctx, "team-a"); err == nil {
		t.Error("the cluster is still known after its namespace was deleted")
	}
	if aware.engaged["team-a"].Err() == nil {
		t.Error("the context of the engaged cluster was not canceled")
	}
}

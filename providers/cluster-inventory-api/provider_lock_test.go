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

package clusterinventoryapi

import (
	"context"
	"sync"
	"testing"
	"time"

	clusterinventoryv1alpha2 "sigs.k8s.io/cluster-inventory-api/apis/v1alpha2"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"

	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/cluster"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	mcmanager "sigs.k8s.io/multicluster-runtime/pkg/manager"
	"sigs.k8s.io/multicluster-runtime/pkg/multicluster"
	"sigs.k8s.io/multicluster-runtime/providers/cluster-inventory-api/kubeconfigstrategy"
)

// staticKubeconfigStrategy returns a fixed kubeconfig for every profile.
type staticKubeconfigStrategy struct{ cfg *rest.Config }

func (s *staticKubeconfigStrategy) GetKubeConfig(_ context.Context, _ client.Client, _ *clusterinventoryv1alpha2.ClusterProfile) (*rest.Config, error) {
	return s.cfg, nil
}

func (s *staticKubeconfigStrategy) CustomWatches() []kubeconfigstrategy.CustomWatch { return nil }

// recordingCache records IndexField calls; WaitForCacheSync always succeeds.
type recordingCache struct {
	cache.Cache
	mu      sync.Mutex
	indexed []string
}

func (c *recordingCache) IndexField(_ context.Context, _ client.Object, field string, _ client.IndexerFunc) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.indexed = append(c.indexed, field)
	return nil
}

func (c *recordingCache) WaitForCacheSync(_ context.Context) bool { return true }

func (c *recordingCache) fields() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.indexed...)
}

// fakeCluster is a minimal cluster.Cluster; only GetCache and Start matter.
type fakeCluster struct {
	cluster.Cluster
	cache *recordingCache
}

func (f *fakeCluster) GetCache() cache.Cache { return f.cache }

func (f *fakeCluster) Start(ctx context.Context) error {
	<-ctx.Done()
	return nil
}

// fakeManager overrides only Engage on the embedded manager interface.
type fakeManager struct {
	mcmanager.Manager
	engage  func(ctx context.Context, name multicluster.ClusterName, cl cluster.Cluster) error
	engaged chan multicluster.ClusterName
}

func (m *fakeManager) Engage(ctx context.Context, name multicluster.ClusterName, cl cluster.Cluster) error {
	if m.engaged != nil {
		m.engaged <- name
	}
	return m.engage(ctx, name, cl)
}

func newLockTestProvider(t *testing.T, profiles []string, newCluster func(ctx context.Context, clp *clusterinventoryv1alpha2.ClusterProfile, cfg *rest.Config, opts ...cluster.Option) (cluster.Cluster, error)) *Provider {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := clusterinventoryv1alpha2.AddToScheme(scheme); err != nil {
		t.Fatalf("failed to register scheme: %v", err)
	}
	objs := make([]client.Object, 0, len(profiles))
	for _, name := range profiles {
		objs = append(objs, &clusterinventoryv1alpha2.ClusterProfile{
			ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: name},
		})
	}
	p, err := New(Options{
		// The strategy is replaced with a fake below; this option only
		// satisfies New()'s validation.
		KubeconfigStrategyOption: kubeconfigstrategy.Option{
			Secret: &kubeconfigstrategy.SecretStrategyOption{ConsumerName: "test"}, //nolint:staticcheck // test fake replaces the strategy field below.
		},
		IsReady: func(_ context.Context, _ *clusterinventoryv1alpha2.ClusterProfile) bool {
			return true
		},
		NewCluster: newCluster,
	})
	if err != nil {
		t.Fatalf("failed to create provider: %v", err)
	}
	p.client = fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
	p.strategy = &staticKubeconfigStrategy{cfg: &rest.Config{Host: "https://member.example.com"}}
	return p
}

// TestGetResponsiveWhileMemberSetupBlocked is the regression test for #229:
// while Reconcile is blocked setting up one ClusterProfile (inside
// NewCluster), Get must still return a previously engaged cluster. Against
// the old lock-holding code the Get below blocks and the test times out.
func TestGetResponsiveWhileMemberSetupBlocked(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	releaseB := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseB) }) }
	// Always unblock the setup goroutine, even on failure paths.
	t.Cleanup(func() { release(); cancel() })

	enteredB := make(chan struct{})
	var enteredOnce sync.Once

	clusterA := &fakeCluster{cache: &recordingCache{}}
	clusterB := &fakeCluster{cache: &recordingCache{}}

	p := newLockTestProvider(t, []string{"a", "b"}, func(ctx context.Context, clp *clusterinventoryv1alpha2.ClusterProfile, _ *rest.Config, _ ...cluster.Option) (cluster.Cluster, error) {
		switch clp.Name {
		case "a":
			return clusterA, nil
		case "b":
			enteredOnce.Do(func() { close(enteredB) })
			select {
			case <-releaseB:
				return clusterB, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		default:
			t.Fatalf("unexpected ClusterProfile %q", clp.Name)
			return nil, nil
		}
	})
	engaged := make(chan multicluster.ClusterName, 4)
	p.mcMgr = &fakeManager{
		engaged: engaged,
		engage: func(_ context.Context, _ multicluster.ClusterName, _ cluster.Cluster) error {
			return nil
		},
	}

	// Engage cluster A through the real Reconcile path.
	if _, err := p.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKey{Namespace: "default", Name: "a"}}); err != nil {
		t.Fatalf("reconcile of cluster A failed: %v", err)
	}
	select {
	case name := <-engaged:
		if name != "default/a" {
			t.Fatalf("unexpected engaged cluster %q", name)
		}
	default:
		t.Fatal("cluster A was not engaged")
	}

	// Start cluster B's reconcile and wait until its setup is blocked.
	done := make(chan error, 1)
	go func() {
		_, err := p.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKey{Namespace: "default", Name: "b"}})
		done <- err
	}()
	select {
	case <-enteredB:
	case <-time.After(10 * time.Second):
		t.Fatal("reconcile of cluster B never entered NewCluster")
	}

	// Get(A) must return while B's setup is blocked.
	type getResult struct {
		cl  cluster.Cluster
		err error
	}
	got := make(chan getResult, 1)
	go func() {
		cl, err := p.Get(ctx, multicluster.ClusterName("default/a"))
		got <- getResult{cl: cl, err: err}
	}()
	select {
	case r := <-got:
		if r.err != nil {
			t.Fatalf("Get(A) returned error while B blocked: %v", r.err)
		}
		if r.cl != cluster.Cluster(clusterA) {
			t.Fatalf("Get(A) returned wrong cluster while B blocked: %v", r.cl)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Get(A) blocked while another member's setup was in progress (#229)")
	}

	// Release B and let its reconcile finish.
	release()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("reconcile of cluster B failed after release: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("reconcile of cluster B did not finish after release")
	}
	if cl, err := p.Get(ctx, multicluster.ClusterName("default/b")); err != nil || cl != cluster.Cluster(clusterB) {
		t.Fatalf("Get(B) after completion = %v, %v; want cluster B", cl, err)
	}
}

// TestIndexFieldDuringBlockedSetup verifies that an indexer registered while
// a new cluster is being set up is applied to that cluster exactly once (not
// missed, not duplicated), and that IndexField itself does not block behind
// the in-progress setup.
func TestIndexFieldDuringBlockedSetup(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	releaseB := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseB) }) }
	t.Cleanup(func() { release(); cancel() })

	enteredB := make(chan struct{})
	var enteredOnce sync.Once

	clusterA := &fakeCluster{cache: &recordingCache{}}
	clusterB := &fakeCluster{cache: &recordingCache{}}

	p := newLockTestProvider(t, []string{"a", "b"}, func(ctx context.Context, clp *clusterinventoryv1alpha2.ClusterProfile, _ *rest.Config, _ ...cluster.Option) (cluster.Cluster, error) {
		switch clp.Name {
		case "a":
			return clusterA, nil
		case "b":
			enteredOnce.Do(func() { close(enteredB) })
			select {
			case <-releaseB:
				return clusterB, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		default:
			t.Fatalf("unexpected ClusterProfile %q", clp.Name)
			return nil, nil
		}
	})
	p.mcMgr = &fakeManager{
		engage: func(_ context.Context, _ multicluster.ClusterName, _ cluster.Cluster) error {
			return nil
		},
	}

	// Engage cluster A.
	if _, err := p.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKey{Namespace: "default", Name: "a"}}); err != nil {
		t.Fatalf("reconcile of cluster A failed: %v", err)
	}

	// Start cluster B's reconcile; wait until setup is blocked.
	done := make(chan error, 1)
	go func() {
		_, err := p.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKey{Namespace: "default", Name: "b"}})
		done <- err
	}()
	select {
	case <-enteredB:
	case <-time.After(10 * time.Second):
		t.Fatal("reconcile of cluster B never entered NewCluster")
	}

	// Register an index while B's setup is blocked; it must not block, must
	// reach A immediately, and must reach B once B publishes.
	idxDone := make(chan error, 1)
	go func() {
		idxDone <- p.IndexField(ctx, &corev1.ConfigMap{}, "type", func(obj client.Object) []string {
			return []string{obj.GetLabels()["type"]}
		})
	}()
	select {
	case err := <-idxDone:
		if err != nil {
			t.Fatalf("IndexField failed while B blocked: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("IndexField blocked behind in-progress cluster setup (#229)")
	}
	if got := clusterA.cache.fields(); len(got) != 1 || got[0] != "type" {
		t.Fatalf("expected index applied once to engaged cluster A, got %v", got)
	}

	release()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("reconcile of cluster B failed after release: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("reconcile of cluster B did not finish after release")
	}
	if got := clusterB.cache.fields(); len(got) != 1 || got[0] != "type" {
		t.Fatalf("expected index applied exactly once to new cluster B, got %v", got)
	}
}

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
	"errors"
	"fmt"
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
	// beforeIndexField, if set, runs at the start of every IndexField call,
	// before the call is recorded. Tests use it to pause a member's setup.
	beforeIndexField func(ctx context.Context) error
}

func (c *recordingCache) IndexField(ctx context.Context, _ client.Object, field string, _ client.IndexerFunc) error {
	if c.beforeIndexField != nil {
		if err := c.beforeIndexField(ctx); err != nil {
			return err
		}
	}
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
// missed, not duplicated), that it is already in place when the cluster is
// engaged, and that IndexField itself does not block behind the in-progress
// setup.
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
	// fieldsAtEngageB receives the indexes present in B's cache when B's
	// Engage starts.
	fieldsAtEngageB := make(chan []string, 1)
	p.mcMgr = &fakeManager{
		engage: func(_ context.Context, name multicluster.ClusterName, _ cluster.Cluster) error {
			if name == lockTestClusterB {
				fieldsAtEngageB <- clusterB.cache.fields()
			}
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
		idxDone <- p.IndexField(ctx, &corev1.ConfigMap{}, lockTestIndexField, func(obj client.Object) []string {
			return []string{obj.GetLabels()[lockTestIndexField]}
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
	if got := clusterA.cache.fields(); len(got) != 1 || got[0] != lockTestIndexField {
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
	select {
	case got := <-fieldsAtEngageB:
		if len(got) != 1 || got[0] != lockTestIndexField {
			t.Fatalf("expected index applied exactly once to cluster B when Engage started, got %v", got)
		}
	default:
		t.Fatal("Engage was not called for cluster B")
	}
	if got := clusterB.cache.fields(); len(got) != 1 || got[0] != lockTestIndexField {
		t.Fatalf("expected index applied exactly once to new cluster B, got %v", got)
	}
}

const (
	// lockTestIndexField is the field name of the index the tests register.
	lockTestIndexField = "type"

	lockTestClusterA = multicluster.ClusterName("default/a")
	lockTestClusterB = multicluster.ClusterName("default/b")
)

// gate pauses a fake callback until the test releases it.
type gate struct {
	entered     chan struct{}
	released    chan struct{}
	enterOnce   sync.Once
	releaseOnce sync.Once
}

// newGate returns a gate that is released on test cleanup, so a paused
// callback never outlives a failed test.
func newGate(t *testing.T) *gate {
	t.Helper()
	g := &gate{entered: make(chan struct{}), released: make(chan struct{})}
	t.Cleanup(g.release)
	return g
}

// pause signals that the callback was reached, then blocks until the gate is
// released or ctx is cancelled.
func (g *gate) pause(ctx context.Context) error {
	g.enterOnce.Do(func() { close(g.entered) })
	select {
	case <-g.released:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (g *gate) release() { g.releaseOnce.Do(func() { close(g.released) }) }

// lockTestEnv is a provider with ClusterProfiles "a" and "b" backed by fake
// clusters and a fake manager whose Engage succeeds immediately.
type lockTestEnv struct {
	ctx      context.Context
	p        *Provider
	mgr      *fakeManager
	clusterA *fakeCluster
	clusterB *fakeCluster
}

func newLockTestEnv(t *testing.T) *lockTestEnv {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	e := &lockTestEnv{
		ctx:      ctx,
		clusterA: &fakeCluster{cache: &recordingCache{}},
		clusterB: &fakeCluster{cache: &recordingCache{}},
		mgr: &fakeManager{
			engage: func(_ context.Context, _ multicluster.ClusterName, _ cluster.Cluster) error {
				return nil
			},
		},
	}
	e.p = newLockTestProvider(t, []string{"a", "b"}, func(_ context.Context, clp *clusterinventoryv1alpha2.ClusterProfile, _ *rest.Config, _ ...cluster.Option) (cluster.Cluster, error) {
		switch clp.Name {
		case "a":
			return e.clusterA, nil
		case "b":
			return e.clusterB, nil
		default:
			return nil, fmt.Errorf("unexpected ClusterProfile %q", clp.Name)
		}
	})
	e.p.mcMgr = e.mgr
	return e
}

// engageA engages cluster A through the real Reconcile path.
func (e *lockTestEnv) engageA(t *testing.T) {
	t.Helper()
	if _, err := e.p.Reconcile(e.ctx, reconcile.Request{NamespacedName: client.ObjectKey{Namespace: "default", Name: "a"}}); err != nil {
		t.Fatalf("reconcile of cluster A failed: %v", err)
	}
}

// reconcileB runs cluster B's reconcile in a goroutine and returns the
// channel its result is delivered on.
func (e *lockTestEnv) reconcileB(ctx context.Context) <-chan error {
	done := make(chan error, 1)
	go func() {
		_, err := e.p.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKey{Namespace: "default", Name: "b"}})
		done <- err
	}()
	return done
}

// registerIndex registers the lockTestIndexField index on the provider.
func (e *lockTestEnv) registerIndex() error {
	return e.p.IndexField(e.ctx, &corev1.ConfigMap{}, lockTestIndexField, func(obj client.Object) []string {
		return []string{obj.GetLabels()[lockTestIndexField]}
	})
}

// waitPaused waits until B's reconcile is paused in g, and fails if the
// reconcile returns first.
func waitPaused(t *testing.T, g *gate, done <-chan error, call string) {
	t.Helper()
	select {
	case <-g.entered:
	case err := <-done:
		t.Fatalf("reconcile of cluster B returned before reaching %s: %v", call, err)
	case <-time.After(10 * time.Second):
		t.Fatalf("reconcile of cluster B never reached %s", call)
	}
}

// waitDone returns the result of B's reconcile.
func waitDone(t *testing.T, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(10 * time.Second):
		t.Fatal("reconcile of cluster B did not finish")
		return nil
	}
}

// requireStillPaused fails if B's reconcile has already returned.
func requireStillPaused(t *testing.T, done <-chan error) {
	t.Helper()
	select {
	case err := <-done:
		t.Fatalf("reconcile of cluster B returned before it was released: %v", err)
	default:
	}
}

// get calls Provider.Get. Get runs in a goroutine only so that a held
// provider lock fails the test with a message instead of hanging it.
func (e *lockTestEnv) get(t *testing.T, name multicluster.ClusterName, when string) (cluster.Cluster, error) {
	t.Helper()
	type getResult struct {
		cl  cluster.Cluster
		err error
	}
	got := make(chan getResult, 1)
	go func() {
		cl, err := e.p.Get(e.ctx, name)
		got <- getResult{cl: cl, err: err}
	}()
	select {
	case r := <-got:
		return r.cl, r.err
	case <-time.After(10 * time.Second):
		t.Fatalf("Get(%s) blocked %s (#229)", name, when)
		return nil, nil
	}
}

// requireGetA verifies that Get returns the exact cluster A.
func (e *lockTestEnv) requireGetA(t *testing.T, when string) {
	t.Helper()
	if cl, err := e.get(t, lockTestClusterA, when); err != nil || cl != cluster.Cluster(e.clusterA) {
		t.Fatalf("Get(A) %s = %v, %v; want cluster A", when, cl, err)
	}
}

// requireBHidden verifies that Get does not return cluster B.
func (e *lockTestEnv) requireBHidden(t *testing.T, when string) {
	t.Helper()
	if cl, err := e.get(t, lockTestClusterB, when); !errors.Is(err, multicluster.ErrClusterNotFound) {
		t.Fatalf("Get(B) %s = %v, %v; want ErrClusterNotFound", when, cl, err)
	}
}

// requireBVisible verifies that Get returns the exact cluster B.
func (e *lockTestEnv) requireBVisible(t *testing.T, when string) {
	t.Helper()
	if cl, err := e.get(t, lockTestClusterB, when); err != nil || cl != cluster.Cluster(e.clusterB) {
		t.Fatalf("Get(B) %s = %v, %v; want cluster B", when, cl, err)
	}
}

// TestGetWhileMemberCallbackBlocked guards the lock scope from #229 at the
// two member calls that follow NewCluster: the new cluster's cache.IndexField
// and manager.Engage. While cluster B is paused inside one of them, Get must
// still return the already engaged cluster A, and must not return B, which
// only becomes visible once it has been engaged. Each subtest fails (Get
// times out) if the matching call is moved back under p.lock.
func TestGetWhileMemberCallbackBlocked(t *testing.T) {
	tests := []struct {
		name string
		// call names the member call B is paused in, for failure messages.
		call string
		// registerIndex registers an index on the provider before any
		// reconcile, so that B's setup calls IndexField on its cache.
		registerIndex bool
		// install wires the gate into B's side of the fakes only; A's
		// callbacks stay unblocked.
		install func(e *lockTestEnv, g *gate)
	}{
		{
			name:          "cache IndexField",
			call:          "cache.IndexField",
			registerIndex: true,
			install: func(e *lockTestEnv, g *gate) {
				e.clusterB.cache.beforeIndexField = g.pause
			},
		},
		{
			name: "manager Engage",
			call: "manager.Engage",
			install: func(e *lockTestEnv, g *gate) {
				e.mgr.engage = func(ctx context.Context, name multicluster.ClusterName, _ cluster.Cluster) error {
					if name == lockTestClusterB {
						return g.pause(ctx)
					}
					return nil
				}
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := newLockTestEnv(t)
			g := newGate(t)
			tc.install(e, g)

			if tc.registerIndex {
				// No cluster exists yet, so this only records the indexer.
				if err := e.registerIndex(); err != nil {
					t.Fatalf("IndexField failed: %v", err)
				}
			}
			e.engageA(t)

			done := e.reconcileB(e.ctx)
			waitPaused(t, g, done, tc.call)

			when := "while cluster B was paused in " + tc.call
			e.requireGetA(t, when)
			e.requireBHidden(t, when)
			requireStillPaused(t, done)

			g.release()
			if err := waitDone(t, done); err != nil {
				t.Fatalf("reconcile of cluster B failed after release: %v", err)
			}
			e.requireBVisible(t, "after cluster B was engaged")
		})
	}
}

// TestClusterStaysHiddenWhenEngageFails verifies that a cluster whose Engage
// fails is never returned by Get, that its context is cancelled so its
// per-cluster work stops, and that the engaged cluster A is unaffected.
func TestClusterStaysHiddenWhenEngageFails(t *testing.T) {
	errEngage := errors.New("engage failed")

	tests := []struct {
		name string
		// cancelWhilePaused pauses B inside Engage and cancels the reconcile
		// context; otherwise Engage returns errEngage right away.
		cancelWhilePaused bool
		wantErr           error
	}{
		{name: "Engage returns an error", wantErr: errEngage},
		{name: "context cancelled while Engage is paused", cancelWhilePaused: true, wantErr: context.Canceled},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := newLockTestEnv(t)
			g := newGate(t)

			// clusterCtxB receives the context cluster B was engaged with.
			clusterCtxB := make(chan context.Context, 1)
			e.mgr.engage = func(ctx context.Context, name multicluster.ClusterName, _ cluster.Cluster) error {
				if name != lockTestClusterB {
					return nil
				}
				clusterCtxB <- ctx
				if tc.cancelWhilePaused {
					return g.pause(ctx)
				}
				return errEngage
			}
			e.engageA(t)

			// B gets its own context so that cancelling it leaves A alone.
			ctxB, cancelB := context.WithCancel(e.ctx)
			defer cancelB()
			done := e.reconcileB(ctxB)
			if tc.cancelWhilePaused {
				waitPaused(t, g, done, "manager.Engage")
				e.requireBHidden(t, "while cluster B was paused in manager.Engage")
				cancelB()
			}

			if err := waitDone(t, done); !errors.Is(err, tc.wantErr) {
				t.Fatalf("reconcile of cluster B returned %v; want %v", err, tc.wantErr)
			}
			e.requireBHidden(t, "after Engage failed")
			e.requireGetA(t, "after Engage failed for cluster B")

			select {
			case ctx := <-clusterCtxB:
				select {
				case <-ctx.Done():
				case <-time.After(10 * time.Second):
					t.Fatal("cluster B's context was not cancelled after Engage failed")
				}
			default:
				t.Fatal("Engage was not called for cluster B")
			}
		})
	}
}

// TestIndexFieldWhileEngagePaused verifies that an indexer registered while
// a new cluster is paused inside Engage does not block, and is applied to
// that cluster exactly once, before the cluster becomes visible through Get.
func TestIndexFieldWhileEngagePaused(t *testing.T) {
	e := newLockTestEnv(t)
	g := newGate(t)
	e.mgr.engage = func(ctx context.Context, name multicluster.ClusterName, _ cluster.Cluster) error {
		if name == lockTestClusterB {
			return g.pause(ctx)
		}
		return nil
	}
	// Record whether B is visible through Get at the moment the index is
	// applied to its cache. The provider calls IndexField without holding
	// its lock, so calling Get from here is safe.
	visibleAtIndex := make(chan bool, 4)
	e.clusterB.cache.beforeIndexField = func(ctx context.Context) error {
		_, err := e.p.Get(ctx, lockTestClusterB)
		visibleAtIndex <- err == nil
		return nil
	}
	e.engageA(t)

	done := e.reconcileB(e.ctx)
	waitPaused(t, g, done, "manager.Engage")

	// Register an index while B is paused in Engage.
	idxDone := make(chan error, 1)
	go func() { idxDone <- e.registerIndex() }()
	select {
	case err := <-idxDone:
		if err != nil {
			t.Fatalf("IndexField failed while cluster B was paused in manager.Engage: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("IndexField blocked while cluster B was paused in manager.Engage (#229)")
	}
	if got := e.clusterA.cache.fields(); len(got) != 1 || got[0] != lockTestIndexField {
		t.Fatalf("expected index applied once to engaged cluster A, got %v", got)
	}
	e.requireBHidden(t, "while cluster B was paused in manager.Engage")
	requireStillPaused(t, done)

	g.release()
	if err := waitDone(t, done); err != nil {
		t.Fatalf("reconcile of cluster B failed after release: %v", err)
	}
	if got := e.clusterB.cache.fields(); len(got) != 1 || got[0] != lockTestIndexField {
		t.Fatalf("expected index applied exactly once to cluster B, got %v", got)
	}
	select {
	case visible := <-visibleAtIndex:
		if visible {
			t.Fatal("cluster B was visible through Get before the pending index was applied to it")
		}
	default:
		t.Fatal("index was never applied to cluster B's cache")
	}
	e.requireBVisible(t, "after cluster B was engaged")
}

/*
Copyright 2026 The Rook Authors. All rights reserved.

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

package leakguard

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	cephv1 "github.com/rook/rook/pkg/apis/ceph.rook.io/v1"
	rookfake "github.com/rook/rook/pkg/client/clientset/versioned/fake"
	cephv1client "github.com/rook/rook/pkg/client/clientset/versioned/typed/ceph.rook.io/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
)

// conditionMessage holds characters that JSON or YAML would escape, so the
// test proves values are written raw, as an exact-match scan needs them.
const conditionMessage = `failed to prepare osd: key "AQBexample+key/value==" & <more>`

func snapshotPath(dir, ns, kind, name string) string {
	return filepath.Join(dir, "snapshots", fmt.Sprintf("%s_%s_%s.txt", ns, kind, name))
}

func readyPool(ns string) *cephv1.CephBlockPool {
	return &cephv1.CephBlockPool{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "replicapool"},
		Status:     &cephv1.CephBlockPoolStatus{Phase: cephv1.ConditionReady},
	}
}

func TestFollowerRecordsConfigMapChanges(t *testing.T) {
	const ns = "rook-ceph"
	ctx := context.Background()
	osdStatus := func(status string) *corev1.ConfigMap {
		return &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "osd-status"},
			Data:       map[string]string{"status": status, "node": "worker-0"},
			BinaryData: map[string][]byte{"blob": []byte("a-binary-value")},
		}
	}
	cs := fake.NewClientset(
		osdStatus("line one\nline two\n"),
		&corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Namespace: "elsewhere", Name: "unguarded"},
			Data:       map[string]string{"k": "v"},
		},
	)
	f, captured, dir := newTestFollower(t, cs)
	path := snapshotPath(dir, ns, "ConfigMap", "osd-status")
	first := "data.node: worker-0\ndata.status: line one\nline two\nbinaryData.blob: a-binary-value\n"
	updated := first + "data.status: completed\n"

	f.Watch(ctx, ns)
	assert.Equal(t, first, readFile(t, path), "Watch returns once the existing ConfigMaps are recorded")

	configMaps := cs.CoreV1().ConfigMaps(ns)
	_, err := configMaps.Update(ctx, osdStatus("completed"), metav1.UpdateOptions{})
	require.NoError(t, err)
	requireLogFile(t, path, updated)

	// One informer delivers events in order, so once the marker is recorded
	// the deletion has been handled.
	require.NoError(t, configMaps.Delete(ctx, "osd-status", metav1.DeleteOptions{}))
	_, err = configMaps.Create(ctx, &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "marker"},
		Data:       map[string]string{"k": "v"},
	}, metav1.CreateOptions{})
	require.NoError(t, err)
	requireLogFile(t, snapshotPath(dir, ns, "ConfigMap", "marker"), "data.k: v\n")
	f.Stop()

	assert.Equal(t, updated, readFile(t, path), "the file of a deleted ConfigMap is kept")
	assert.NoFileExists(t, snapshotPath(dir, "elsewhere", "ConfigMap", "unguarded"))
	for p, mode := range map[string]os.FileMode{path: 0o600, filepath.Dir(path): 0o700 | os.ModeDir} {
		info, err := os.Stat(p)
		require.NoError(t, err)
		assert.Equal(t, mode, info.Mode(), p)
	}
	require.NoError(t, f.Err())
	assert.Empty(t, captured.get())
}

func TestFollowerRecordsEventMessage(t *testing.T) {
	const ns = "operator"
	cs := fake.NewClientset()
	f, captured, dir := newTestFollower(t, cs)

	f.Watch(context.Background(), ns)
	_, err := cs.CoreV1().Events(ns).Create(context.Background(), &corev1.Event{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "pod.17a"},
		Message:    "Back-off restarting failed container",
	}, metav1.CreateOptions{})
	require.NoError(t, err)
	requireLogFile(t, snapshotPath(dir, ns, "Event", "pod.17a"), "message: Back-off restarting failed container\n")
	f.Stop()

	require.NoError(t, f.Err())
	assert.Empty(t, captured.get())
}

func TestFollowerRecordsCephStatusUpdates(t *testing.T) {
	const ns = "rook-ceph"
	ctx := context.Background()
	cluster := &cephv1.CephCluster{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "my-cluster"},
		Status: cephv1.ClusterStatus{
			Phase:      cephv1.ConditionProgressing,
			Conditions: []cephv1.Condition{{Type: cephv1.ConditionProgressing, Message: conditionMessage}},
		},
	}
	rcs := rookfake.NewSimpleClientset(
		cluster,
		readyPool(ns),
		&cephv1.CephObjectStore{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "no-status"}},
	)
	f, captured, dir := newRookFollower(t, fake.NewClientset(), rcs)
	path := snapshotPath(dir, ns, "CephCluster", "my-cluster")

	f.Watch(ctx, ns)
	recorded := readFile(t, path)
	assert.Contains(t, recorded, "status.conditions[0].message: "+conditionMessage+"\n")
	assert.Contains(t, recorded, "status.phase: Progressing\n")
	assert.Equal(t, "status.phase: Ready\n", readFile(t, snapshotPath(dir, ns, "CephBlockPool", "replicapool")))
	assert.NoFileExists(t, snapshotPath(dir, ns, "CephObjectStore", "no-status"))

	ready := cluster.DeepCopy()
	ready.Status.Phase = cephv1.ConditionReady
	_, err := rcs.CephV1().CephClusters(ns).Update(ctx, ready, metav1.UpdateOptions{})
	require.NoError(t, err)
	requireLogFile(t, path, recorded+"status.phase: Ready\n")
	f.Stop()

	require.NoError(t, f.Err())
	assert.Empty(t, captured.get())
}

func TestFollowerSkipsCephKindsNotInstalled(t *testing.T) {
	const ns = "rook-ceph"
	rcs := rookfake.NewSimpleClientset(readyPool(ns))
	var mu sync.Mutex
	lists := map[string]int{}
	rcs.PrependReactor("list", "*", func(action k8stesting.Action) (bool, runtime.Object, error) {
		resource := action.GetResource()
		mu.Lock()
		lists[resource.Resource]++
		mu.Unlock()
		switch resource.Resource {
		case "cephnfses":
			return true, nil, apierrors.NewNotFound(resource.GroupResource(), "")
		case "cephclusters":
			return true, nil, &meta.NoKindMatchError{GroupKind: schema.GroupKind{Group: "ceph.rook.io", Kind: "CephCluster"}}
		}
		return false, nil, nil
	})
	f, captured, dir := newRookFollower(t, fake.NewClientset(), rcs)
	f.cephKindPoll = time.Hour

	ctx, cancel := context.WithTimeout(context.Background(), waitFor)
	defer cancel()
	f.Watch(ctx, ns)
	require.NoError(t, ctx.Err(), "Watch must not wait for a kind that is not installed")
	assert.Equal(t, "status.phase: Ready\n", readFile(t, snapshotPath(dir, ns, "CephBlockPool", "replicapool")))
	f.Stop()

	require.NoError(t, f.Err())
	assert.Empty(t, captured.get())
	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, 1, lists["cephnfses"], "only the probe lists a kind that is not installed")
	assert.Equal(t, 1, lists["cephclusters"], "only the probe lists a kind that is not installed")
}

func TestFollowerWatchesCephKindOnceInstalled(t *testing.T) {
	const ns = "rook-ceph"
	var installed atomic.Bool
	rcs := rookfake.NewSimpleClientset()
	rcs.PrependReactor("list", "cephblockpools", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if installed.Load() {
			return false, nil, nil
		}
		return true, nil, apierrors.NewNotFound(action.GetResource().GroupResource(), "")
	})
	f, captured, dir := newRookFollower(t, fake.NewClientset(), rcs)
	f.cephKindPoll = 10 * time.Millisecond

	f.Watch(context.Background(), ns)
	installed.Store(true)
	_, err := rcs.CephV1().CephBlockPools(ns).Create(context.Background(), readyPool(ns), metav1.CreateOptions{})
	require.NoError(t, err)
	requireLogFile(t, snapshotPath(dir, ns, "CephBlockPool", "replicapool"), "status.phase: Ready\n")
	f.Stop()

	require.NoError(t, f.Err())
	assert.Empty(t, captured.get())
}

func TestFollowerReportsCephKindNeverListed(t *testing.T) {
	rcs := rookfake.NewSimpleClientset()
	rcs.PrependReactor("list", "cephclusters", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("connection refused")
	})
	f, captured, _ := newRookFollower(t, fake.NewClientset(), rcs)
	f.syncTimeout = 100 * time.Millisecond

	f.Watch(context.Background(), "rook-ceph")
	f.Stop()

	err := f.Err()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "watching namespace rook-ceph: its ")
	assert.Contains(t, err.Error(), "CephCluster resources were not listed within 100ms")
	assert.Len(t, captured.get(), 1)
}

func TestFollowerReportsCephKindInstalledLateNeverListed(t *testing.T) {
	var installed atomic.Bool
	rcs := rookfake.NewSimpleClientset()
	rcs.PrependReactor("list", "cephblockpools", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if !installed.Load() {
			return true, nil, apierrors.NewNotFound(action.GetResource().GroupResource(), "")
		}
		return true, nil, errors.New("connection refused")
	})
	f, _, _ := newRookFollower(t, fake.NewClientset(), rcs)
	f.cephKindPoll = 10 * time.Millisecond
	f.syncTimeout = 100 * time.Millisecond

	f.Watch(context.Background(), "rook-ceph")
	installed.Store(true)
	require.Eventually(t, func() bool { return f.Err() != nil }, 5*time.Second, 10*time.Millisecond)
	f.Stop()

	err := f.Err()
	assert.Contains(t, err.Error(), "watching namespace rook-ceph: its ")
	assert.Contains(t, err.Error(), "CephBlockPool resources were not listed within 100ms")
}

func TestIgnoreRemovedCRDPassesOtherErrors(t *testing.T) {
	var handled []error
	saved := utilruntime.ErrorHandlers
	utilruntime.ErrorHandlers = []utilruntime.ErrorHandler{func(_ context.Context, err error, _ string, _ ...any) {
		handled = append(handled, err)
	}}
	t.Cleanup(func() { utilruntime.ErrorHandlers = saved })
	r := cache.NewReflector(&cache.ListWatch{}, &cephv1.CephCluster{}, cache.NewStore(cache.MetaNamespaceKeyFunc), 0)
	gone := fmt.Errorf("failed to list *v1.CephCluster: %w",
		apierrors.NewNotFound(schema.GroupResource{Group: "ceph.rook.io", Resource: "cephclusters"}, ""))
	unmatched := &meta.NoKindMatchError{GroupKind: schema.GroupKind{Group: "ceph.rook.io", Kind: "CephCluster"}}
	refused := errors.New("connection refused")

	for _, err := range []error{gone, unmatched, refused} {
		ignoreRemovedCRD(context.Background(), r, err)
	}

	assert.Equal(t, []error{refused}, handled)
}

// Every getter of CephV1Interface except RESTClient lists one namespaced kind,
// so a kind added to the clientset without a table entry fails here.
func TestCephKindsCoverCephV1Interface(t *testing.T) {
	getters := reflect.TypeFor[cephv1client.CephV1Interface]().NumMethod() - 1
	kinds := map[string]bool{}
	for _, k := range cephKinds {
		kinds[k.kind] = true
		t.Run(k.kind, func(t *testing.T) {
			rcs := rookfake.NewSimpleClientset()
			var mu sync.Mutex
			var listed []string
			rcs.PrependReactor("list", "*", func(action k8stesting.Action) (bool, runtime.Object, error) {
				mu.Lock()
				defer mu.Unlock()
				listed = append(listed, action.GetResource().Resource)
				return false, nil, nil
			})

			list, err := k.list(context.Background(), rcs.CephV1(), "rook-ceph")
			require.NoError(t, err)
			assert.Equal(t, "*v1."+k.kind+"List", fmt.Sprintf("%T", list), "the probe lists another kind")

			ctx, cancel := context.WithCancel(context.Background())
			informer := k.informer(rcs, "rook-ceph", 0, cache.Indexers{})
			var wg sync.WaitGroup
			wg.Go(func() { informer.RunWithContext(ctx) })
			synced := assert.Eventually(t, informer.HasSynced, waitFor, pollTick)
			cancel()
			wg.Wait()
			require.True(t, synced)

			mu.Lock()
			defer mu.Unlock()
			require.Len(t, listed, 2)
			assert.Equal(t, listed[0], listed[1], "the informer lists another kind than the probe")
		})
	}
	assert.Len(t, kinds, len(cephKinds), "a kind is listed twice")
	assert.Len(t, cephKinds, getters)
}

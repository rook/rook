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
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	cephv1 "github.com/rook/rook/pkg/apis/ceph.rook.io/v1"
	rookclient "github.com/rook/rook/pkg/client/clientset/versioned"
	cephv1client "github.com/rook/rook/pkg/client/clientset/versioned/typed/ceph.rook.io/v1"
	cephinformers "github.com/rook/rook/pkg/client/informers/externalversions/ceph.rook.io/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/cache"
)

type listFunc func(ctx context.Context, c cephv1client.CephV1Interface, ns string) (runtime.Object, error)

type informerFunc func(c rookclient.Interface, ns string, resync time.Duration, indexers cache.Indexers) cache.SharedIndexInformer

type cephKind struct {
	kind string
	// list probes whether the kind's CRD is installed.
	list     listFunc
	informer informerFunc
}

// lister adapts a getter of CephV1Interface, such as
// CephV1Interface.CephClusters, to a listFunc listing one object at most; L
// is its List's result type.
func lister[L runtime.Object, C interface {
	List(context.Context, metav1.ListOptions) (L, error)
}](get func(cephv1client.CephV1Interface, string) C,
) listFunc {
	return func(ctx context.Context, c cephv1client.CephV1Interface, ns string) (runtime.Object, error) {
		return get(c, ns).List(ctx, metav1.ListOptions{Limit: 1})
	}
}

// cephKinds lists every kind of CephV1Interface, all namespaced, whose
// status the Follower records.
var cephKinds = []cephKind{
	{"CephBlockPool", lister[*cephv1.CephBlockPoolList](cephv1client.CephV1Interface.CephBlockPools), cephinformers.NewCephBlockPoolInformer},
	{"CephBlockPoolRadosNamespace", lister[*cephv1.CephBlockPoolRadosNamespaceList](cephv1client.CephV1Interface.CephBlockPoolRadosNamespaces), cephinformers.NewCephBlockPoolRadosNamespaceInformer},
	{"CephBucketNotification", lister[*cephv1.CephBucketNotificationList](cephv1client.CephV1Interface.CephBucketNotifications), cephinformers.NewCephBucketNotificationInformer},
	{"CephBucketTopic", lister[*cephv1.CephBucketTopicList](cephv1client.CephV1Interface.CephBucketTopics), cephinformers.NewCephBucketTopicInformer},
	{"CephCOSIDriver", lister[*cephv1.CephCOSIDriverList](cephv1client.CephV1Interface.CephCOSIDrivers), cephinformers.NewCephCOSIDriverInformer},
	{"CephClient", lister[*cephv1.CephClientList](cephv1client.CephV1Interface.CephClients), cephinformers.NewCephClientInformer},
	{"CephCluster", lister[*cephv1.CephClusterList](cephv1client.CephV1Interface.CephClusters), cephinformers.NewCephClusterInformer},
	{"CephFilesystem", lister[*cephv1.CephFilesystemList](cephv1client.CephV1Interface.CephFilesystems), cephinformers.NewCephFilesystemInformer},
	{"CephFilesystemMirror", lister[*cephv1.CephFilesystemMirrorList](cephv1client.CephV1Interface.CephFilesystemMirrors), cephinformers.NewCephFilesystemMirrorInformer},
	{"CephFilesystemSubVolumeGroup", lister[*cephv1.CephFilesystemSubVolumeGroupList](cephv1client.CephV1Interface.CephFilesystemSubVolumeGroups), cephinformers.NewCephFilesystemSubVolumeGroupInformer},
	{"CephNFS", lister[*cephv1.CephNFSList](cephv1client.CephV1Interface.CephNFSes), cephinformers.NewCephNFSInformer},
	{"CephNVMeOFGateway", lister[*cephv1.CephNVMeOFGatewayList](cephv1client.CephV1Interface.CephNVMeOFGateways), cephinformers.NewCephNVMeOFGatewayInformer},
	{"CephObjectRealm", lister[*cephv1.CephObjectRealmList](cephv1client.CephV1Interface.CephObjectRealms), cephinformers.NewCephObjectRealmInformer},
	{"CephObjectStore", lister[*cephv1.CephObjectStoreList](cephv1client.CephV1Interface.CephObjectStores), cephinformers.NewCephObjectStoreInformer},
	{"CephObjectStoreAccount", lister[*cephv1.CephObjectStoreAccountList](cephv1client.CephV1Interface.CephObjectStoreAccounts), cephinformers.NewCephObjectStoreAccountInformer},
	{"CephObjectStoreUser", lister[*cephv1.CephObjectStoreUserList](cephv1client.CephV1Interface.CephObjectStoreUsers), cephinformers.NewCephObjectStoreUserInformer},
	{"CephObjectZone", lister[*cephv1.CephObjectZoneList](cephv1client.CephV1Interface.CephObjectZones), cephinformers.NewCephObjectZoneInformer},
	{"CephObjectZoneGroup", lister[*cephv1.CephObjectZoneGroupList](cephv1client.CephV1Interface.CephObjectZoneGroups), cephinformers.NewCephObjectZoneGroupInformer},
	{"CephRBDMirror", lister[*cephv1.CephRBDMirrorList](cephv1client.CephV1Interface.CephRBDMirrors), cephinformers.NewCephRBDMirrorInformer},
}

// probeCephKinds splits kinds into those whose CRD is installed and those
// whose CRD is not. A kind whose probe fails otherwise counts as installed, so
// that its informer retries and the sync timeout decides.
func (f *Follower) probeCephKinds(ctx context.Context, namespace string, kinds []cephKind) (installed, missing []cephKind) {
	for _, k := range kinds {
		_, err := k.list(ctx, f.rcs.CephV1(), namespace)
		if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
			missing = append(missing, k)
			continue
		}
		installed = append(installed, k)
	}
	return installed, missing
}

// watchCephKinds runs an informer recording the status of each of kinds in
// namespace until ctx is done; f.mu must be held.
func (f *Follower) watchCephKinds(ctx context.Context, namespace string, kinds []cephKind) ([]watched, error) {
	var watches []watched
	for _, k := range kinds {
		informer := k.informer(f.rcs, namespace, 0, cache.Indexers{})
		if err := informer.SetWatchErrorHandlerWithContext(ignoreRemovedCRD); err != nil {
			return nil, err
		}
		synced, err := f.run(ctx, informer, recorder(f, k.kind, statusFields))
		if err != nil {
			return nil, err
		}
		watches = append(watches, watched{what: k.kind + " resources", synced: synced})
	}
	return watches, nil
}

// ignoreRemovedCRD handles a Ceph kind informer's watch errors as client-go
// does, except a list that fails because the kind's CRD is gone: the teardown
// deletes Rook's CRDs before the check stops the informer, and the reflector
// would log every retry until then.
func ignoreRemovedCRD(ctx context.Context, r *cache.Reflector, err error) {
	if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
		return
	}
	cache.DefaultWatchErrorHandler(ctx, r, err)
}

// watchCephKindsOnceInstalled probes kinds in namespace every cephKindPoll
// until ctx is done, and watches each kind once its CRD is installed: the
// guard starts before Rook's CRDs are created.
func (f *Follower) watchCephKindsOnceInstalled(ctx context.Context, namespace string, kinds []cephKind) {
	ticker := time.NewTicker(f.cephKindPoll)
	defer ticker.Stop()
	for len(kinds) > 0 {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		syncCtx, cancel := context.WithTimeout(ctx, f.syncTimeout)
		var installed []cephKind
		installed, kinds = f.probeCephKinds(syncCtx, namespace, kinds)
		if len(installed) > 0 {
			var watches []watched
			var err error
			f.mu.Lock()
			if !f.stopped {
				watches, err = f.watchCephKinds(ctx, namespace, installed)
			}
			f.mu.Unlock()
			if err != nil {
				f.fail(fmt.Errorf("watching namespace %s: %w", namespace, err))
			}
			f.awaitListed(syncCtx, ctx, namespace, watches)
		}
		cancel()
	}
}

// recorder returns an informer handler that appends the fields render gives
// each object, of kind, to <dir>/snapshots/<namespace>_<kind>_<name>.txt.
func recorder[T metav1.Object](f *Follower, kind string, render func(T) (fields, error)) func(any) {
	return func(obj any) {
		o, ok := obj.(T)
		if !ok {
			return
		}
		fs, err := render(o)
		if err == nil {
			name := fmt.Sprintf("%s_%s_%s.txt", o.GetNamespace(), kind, o.GetName())
			err = f.appendNew(filepath.Join("snapshots", name), fs)
		}
		if err != nil {
			f.fail(fmt.Errorf("writing the snapshot of %s %s/%s: %w", kind, o.GetNamespace(), o.GetName(), err))
		}
	}
}

func configMapFields(cm *corev1.ConfigMap) (fields, error) {
	var fs fields
	for _, key := range slices.Sorted(maps.Keys(cm.Data)) {
		writeField(&fs, "data."+key, cm.Data[key])
	}
	for _, key := range slices.Sorted(maps.Keys(cm.BinaryData)) {
		writeField(&fs, "binaryData."+key, string(cm.BinaryData[key]))
	}
	return fs, nil
}

func eventFields(ev *corev1.Event) (fields, error) {
	var fs fields
	writeField(&fs, "message", ev.Message)
	return fs, nil
}

// statusFields renders the status of a Ceph custom resource, if it has one.
func statusFields(obj metav1.Object) (fields, error) {
	u, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
	if err != nil {
		return nil, err
	}
	var fs fields
	if status, ok := u["status"]; ok && status != nil {
		writeFlattened(&fs, "status", status)
	}
	return fs, nil
}

// fields are rendered "name: value" fields, each a line unless its value
// spans lines.
type fields []string

// writeFlattened adds each leaf of an unstructured value as a field named by
// its path, e.g. status.conditions[0].message, with map keys sorted.
func writeFlattened(fs *fields, path string, v any) {
	switch v := v.(type) {
	case map[string]any:
		for _, key := range slices.Sorted(maps.Keys(v)) {
			writeFlattened(fs, path+"."+key, v[key])
		}
	case []any:
		for i, elem := range v {
			writeFlattened(fs, path+"["+strconv.Itoa(i)+"]", elem)
		}
	case string:
		writeField(fs, path, v)
	default:
		writeField(fs, path, fmt.Sprint(v))
	}
}

// writeField adds the field name with value, unescaped, so a secret in it
// reads as it would in a log.
func writeField(fs *fields, name, value string) {
	field := name + ": " + value
	if !strings.HasSuffix(value, "\n") {
		field += "\n"
	}
	*fs = append(*fs, field)
}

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

package objectuser

import (
	"context"
	"fmt"

	bktv1alpha1 "github.com/kube-object-storage/lib-bucket-provisioner/pkg/apis/objectbucket.io/v1alpha1"
	"github.com/pkg/errors"
	cephv1 "github.com/rook/rook/pkg/apis/ceph.rook.io/v1"
	opcontroller "github.com/rook/rook/pkg/operator/ceph/controller"
	"github.com/rook/rook/pkg/operator/ceph/object/bucket"
	"github.com/rook/rook/pkg/util/dependents"
	"github.com/rook/rook/pkg/util/log"
	"k8s.io/apimachinery/pkg/api/meta"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// purgeDependents returns Kubernetes resources that still depend on the same RGW uid as user
// and would have their buckets destroyed if the user were removed with purge-data.
func purgeDependents(
	ctx context.Context,
	k8sClient client.Client,
	user *cephv1.CephObjectStoreUser,
) (*dependents.DependentList, error) {
	storeNS := clusterStoreNamespace(user)
	deps := dependents.NewDependentList()

	if err := addDependentObjectBuckets(ctx, k8sClient, user, storeNS, deps); err != nil {
		return deps, err
	}
	if err := addDependentUsers(ctx, k8sClient, user, storeNS, deps); err != nil {
		return deps, err
	}

	return deps, nil
}

func addDependentObjectBuckets(
	ctx context.Context,
	k8sClient client.Client,
	user *cephv1.CephObjectStoreUser,
	storeNS string,
	deps *dependents.DependentList,
) error {
	nsName := opcontroller.NsName(user.Namespace, user.Name)
	obList := &bktv1alpha1.ObjectBucketList{}
	if err := k8sClient.List(ctx, obList); err != nil {
		if meta.IsNoMatchError(err) {
			return nil
		}
		return errors.Wrapf(err, "failed to list ObjectBuckets to check dependents of CephObjectStoreUser %q", nsName)
	}

	for i := range obList.Items {
		ob := &obList.Items[i]
		if !objectBucketReferencesUser(ob, user, storeNS) {
			continue
		}
		deps.Add("ObjectBuckets", ob.Name)
		log.NamedDebug(nsName, logger, "found ObjectBucket %q referencing CephObjectStoreUser %q", ob.Name, nsName)
	}

	return nil
}

func objectBucketReferencesUser(ob *bktv1alpha1.ObjectBucket, user *cephv1.CephObjectStoreUser, storeNS string) bool {
	if ob.Spec.Connection == nil || ob.Spec.Connection.AdditionalState == nil {
		return false
	}
	state := ob.Spec.Connection.AdditionalState
	if state[bucket.ObjectStoreName] != user.Spec.Store || state[bucket.ObjectStoreNamespace] != storeNS {
		return false
	}
	return state["bucketOwner"] == user.Name || state[bucket.CephUser] == user.Name
}

func addDependentUsers(
	ctx context.Context,
	k8sClient client.Client,
	user *cephv1.CephObjectStoreUser,
	storeNS string,
	deps *dependents.DependentList,
) error {
	nsName := opcontroller.NsName(user.Namespace, user.Name)
	userList := &cephv1.CephObjectStoreUserList{}
	if err := k8sClient.List(ctx, userList); err != nil {
		return errors.Wrapf(err, "failed to list CephObjectStoreUsers to check dependents of CephObjectStoreUser %q", nsName)
	}

	for i := range userList.Items {
		other := &userList.Items[i]
		if other.Namespace == user.Namespace && other.Name == user.Name {
			continue
		}
		if other.Name != user.Name || other.Spec.Store != user.Spec.Store || clusterStoreNamespace(other) != storeNS {
			continue
		}
		otherName := fmt.Sprintf("%s/%s", other.Namespace, other.Name)
		deps.Add("CephObjectStoreUsers", otherName)
		log.NamedDebug(nsName, logger, "found same-named CephObjectStoreUser %q sharing RGW uid with %q", otherName, nsName)
	}

	return nil
}

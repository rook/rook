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
	"testing"

	bktv1alpha1 "github.com/kube-object-storage/lib-bucket-provisioner/pkg/apis/objectbucket.io/v1alpha1"
	cephv1 "github.com/rook/rook/pkg/apis/ceph.rook.io/v1"
	"github.com/rook/rook/pkg/operator/ceph/object/bucket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestPurgeDependents(t *testing.T) {
	s := runtime.NewScheme()
	require.NoError(t, cephv1.AddToScheme(s))
	require.NoError(t, bktv1alpha1.AddToScheme(s))

	targetUser := &cephv1.CephObjectStoreUser{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "my-user",
			Namespace: "rook-ceph",
		},
		Spec: cephv1.ObjectStoreUserSpec{
			Store: "my-store",
		},
	}

	makeOB := func(obName, storeName, storeNS, cephUser, bucketOwner string) *bktv1alpha1.ObjectBucket {
		state := map[string]string{
			bucket.ObjectStoreName:      storeName,
			bucket.ObjectStoreNamespace: storeNS,
		}
		if cephUser != "" {
			state[bucket.CephUser] = cephUser
		}
		if bucketOwner != "" {
			state["bucketOwner"] = bucketOwner
		}
		return &bktv1alpha1.ObjectBucket{
			ObjectMeta: metav1.ObjectMeta{Name: obName},
			Spec: bktv1alpha1.ObjectBucketSpec{
				Connection: &bktv1alpha1.Connection{
					AdditionalState: state,
				},
			},
		}
	}

	t.Run("no dependents", func(t *testing.T) {
		cl := fake.NewClientBuilder().WithScheme(s).WithObjects(targetUser).Build()
		deps, err := purgeDependents(t.Context(), cl, targetUser)
		require.NoError(t, err)
		assert.True(t, deps.Empty())
	})

	t.Run("ObjectBucket with matching bucketOwner blocks purge", func(t *testing.T) {
		ob := makeOB("obc-default-my-bucket", "my-store", "rook-ceph", "my-user", "my-user")
		cl := fake.NewClientBuilder().WithScheme(s).WithObjects(targetUser, ob).Build()
		deps, err := purgeDependents(t.Context(), cl, targetUser)
		require.NoError(t, err)
		assert.False(t, deps.Empty())
		assert.Equal(t, []string{"obc-default-my-bucket"}, deps.OfKind("ObjectBuckets"))
	})

	t.Run("ObjectBucket with matching cephUser blocks purge", func(t *testing.T) {
		ob := makeOB("obc-default-legacy-bucket", "my-store", "rook-ceph", "my-user", "")
		cl := fake.NewClientBuilder().WithScheme(s).WithObjects(targetUser, ob).Build()
		deps, err := purgeDependents(t.Context(), cl, targetUser)
		require.NoError(t, err)
		assert.False(t, deps.Empty())
		assert.Equal(t, []string{"obc-default-legacy-bucket"}, deps.OfKind("ObjectBuckets"))
	})

	t.Run("ObjectBucket for different store or user does not block", func(t *testing.T) {
		obOtherStore := makeOB("obc-other-store", "other-store", "rook-ceph", "my-user", "my-user")
		obOtherUser := makeOB("obc-other-user", "my-store", "rook-ceph", "other-user", "other-user")
		obOtherNS := makeOB("obc-other-ns", "my-store", "other-ns", "my-user", "my-user")
		cl := fake.NewClientBuilder().WithScheme(s).WithObjects(targetUser, obOtherStore, obOtherUser, obOtherNS).Build()
		deps, err := purgeDependents(t.Context(), cl, targetUser)
		require.NoError(t, err)
		assert.True(t, deps.Empty())
	})

	t.Run("same-named user in another namespace sharing store blocks purge", func(t *testing.T) {
		otherUser := &cephv1.CephObjectStoreUser{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "my-user",
				Namespace: "team-b",
			},
			Spec: cephv1.ObjectStoreUserSpec{
				Store:            "my-store",
				ClusterNamespace: "rook-ceph",
			},
		}
		cl := fake.NewClientBuilder().WithScheme(s).WithObjects(targetUser, otherUser).Build()
		deps, err := purgeDependents(t.Context(), cl, targetUser)
		require.NoError(t, err)
		assert.False(t, deps.Empty())
		assert.Equal(t, []string{"team-b/my-user"}, deps.OfKind("CephObjectStoreUsers"))
	})

	t.Run("same-named user in another namespace for different store does not block", func(t *testing.T) {
		otherUser := &cephv1.CephObjectStoreUser{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "my-user",
				Namespace: "team-b",
			},
			Spec: cephv1.ObjectStoreUserSpec{
				Store:            "other-store",
				ClusterNamespace: "rook-ceph",
			},
		}
		cl := fake.NewClientBuilder().WithScheme(s).WithObjects(targetUser, otherUser).Build()
		deps, err := purgeDependents(t.Context(), cl, targetUser)
		require.NoError(t, err)
		assert.True(t, deps.Empty())
	})

	t.Run("reports both ObjectBuckets and same-named CephObjectStoreUsers", func(t *testing.T) {
		ob := makeOB("obc-default-shared", "my-store", "rook-ceph", "my-user", "my-user")
		otherUser := &cephv1.CephObjectStoreUser{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "my-user",
				Namespace: "team-b",
			},
			Spec: cephv1.ObjectStoreUserSpec{
				Store:            "my-store",
				ClusterNamespace: "rook-ceph",
			},
		}
		objs := []client.Object{targetUser, ob, otherUser}
		cl := fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).Build()
		deps, err := purgeDependents(t.Context(), cl, targetUser)
		require.NoError(t, err)
		assert.Equal(t, []string{"obc-default-shared"}, deps.OfKind("ObjectBuckets"))
		assert.Equal(t, []string{"team-b/my-user"}, deps.OfKind("CephObjectStoreUsers"))
	})
}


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

package tags

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	smithy "github.com/aws/smithy-go"
	bktv1alpha1 "github.com/kube-object-storage/lib-bucket-provisioner/pkg/apis/objectbucket.io/v1alpha1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"

	rgw "github.com/rook/rook/pkg/operator/ceph/object"
	"github.com/rook/rook/tests/framework/installer"
	"github.com/rook/rook/tests/framework/utils"
	"github.com/rook/rook/tests/integration/object/util/fixture"
	"github.com/rook/rook/tests/integration/object/util/obc"
	"github.com/rook/rook/tests/integration/object/util/sharedstore"
	"github.com/rook/rook/tests/integration/object/util/wait4"
)

// requireTagsApplied waits until the bucket's live tag set equals expected.
func requireTagsApplied(ctx context.Context, t *testing.T, s3agent *rgw.S3Agent, bucket string, expected map[string]string) {
	t.Helper()

	wait4.RequireEventually(ctx, t, wait4.TimeoutShort, "bucket tags applied", func(ctx context.Context) error {
		resp, err := s3agent.Client.GetBucketTagging(ctx, &s3.GetBucketTaggingInput{Bucket: &bucket})
		if err != nil {
			return err
		}
		live := map[string]string{}
		for _, tag := range resp.TagSet {
			live[aws.ToString(tag.Key)] = aws.ToString(tag.Value)
		}
		if !maps.Equal(expected, live) {
			return fmt.Errorf("bucket tags not in sync: want %v, got %v", expected, live)
		}
		return nil
	})
}

const Namespace = "test-buckettags"

func TestObjectBucketClaimTags(t *testing.T, k8sh *utils.K8sHelper, store *sharedstore.Sharedstore) {
	var (
		defaultName = Namespace
		objectStore = store.ObjectStore()

		ns = &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				Name: defaultName,
			},
		}

		storageClass = obc.StorageClass(defaultName, objectStore)

		bucketName = defaultName + "-obc1"

		obc1 = &bktv1alpha1.ObjectBucketClaim{
			ObjectMeta: metav1.ObjectMeta{
				Name:      bucketName,
				Namespace: ns.Name,
			},
			Spec: bktv1alpha1.ObjectBucketClaimSpec{
				BucketName:       bucketName,
				StorageClassName: storageClass.Name,
				AdditionalConfig: map[string]string{"bucketTags": `{"team":"storage","app":"photos"}`},
			},
		}

		// a StorageClass naming an existing bucket makes its OBCs Grants rather than Provisions
		staticStorageClass = obc.StorageClass(defaultName+"-static", objectStore)

		grantObc = &bktv1alpha1.ObjectBucketClaim{
			ObjectMeta: metav1.ObjectMeta{
				Name:      defaultName + "-grant",
				Namespace: ns.Name,
			},
			Spec: bktv1alpha1.ObjectBucketClaimSpec{
				StorageClassName: staticStorageClass.Name,
				AdditionalConfig: map[string]string{"bucketTags": `{"team":"other"}`},
			},
		}

		obcClient        = k8sh.BucketClientset.ObjectbucketV1alpha1().ObjectBucketClaims(ns.Name)
		operatorNs       = installer.SystemNamespace(objectStore.Namespace)
		operatorSelector = labels.SelectorFromSet(labels.Set{"app": "rook-ceph-operator"})
	)
	staticStorageClass.Parameters["bucketName"] = bucketName

	t.Run("ObjectBucketClaim tags", func(t *testing.T) {
		ctx := t.Context()

		fixture.RequireNamespace(t, k8sh, ns)
		fixture.RequireStorageClass(t, k8sh, storageClass)

		obc.RequireBound(ctx, t, k8sh, obc1)
		s3agent := obc.NewS3Agent(ctx, t, k8sh, store, ns.Name, obc1.Name)

		t.Run(fmt.Sprintf("tags are applied to bucket %q", bucketName), func(t *testing.T) {
			requireTagsApplied(ctx, t, s3agent, bucketName, map[string]string{"team": "storage", "app": "photos"})
		})

		fixture.RequireStorageClass(t, k8sh, staticStorageClass)

		t.Run(fmt.Sprintf("create obc %q with bucketTags for existing bucket %q", grantObc.Name, bucketName), func(t *testing.T) {
			_, err := obcClient.Create(ctx, grantObc, metav1.CreateOptions{})
			require.NoError(t, err)
		})

		t.Run(fmt.Sprintf("operator refuses obc %q", grantObc.Name), func(t *testing.T) {
			wait4.AssertPodLog(ctx, t, k8sh, operatorNs, operatorSelector, wait4.TimeoutShort, func(line string) bool {
				return strings.Contains(line, "bucketTags cannot be set") && strings.Contains(line, bucketName)
			})

			live, err := obcClient.Get(ctx, grantObc.Name, metav1.GetOptions{})
			require.NoError(t, err)
			assert.EqualValues(t, bktv1alpha1.ObjectBucketClaimStatusPhasePending, live.Status.Phase)
			assert.Empty(t, live.Spec.ObjectBucketName)
		})

		t.Run(fmt.Sprintf("delete obc %q", grantObc.Name), func(t *testing.T) {
			wait4.AssertDelete(ctx, t, obcClient, grantObc.Name, wait4.TimeoutShort)
		})

		t.Run(fmt.Sprintf("tags of bucket %q are unchanged", bucketName), func(t *testing.T) {
			requireTagsApplied(ctx, t, s3agent, bucketName, map[string]string{"team": "storage", "app": "photos"})
		})

		t.Run(fmt.Sprintf("update obc %q bucketTags", obc1.Name), func(t *testing.T) {
			obc.Update(ctx, t, k8sh, ns.Name, obc1.Name, func(live *bktv1alpha1.ObjectBucketClaim) {
				live.Spec.AdditionalConfig["bucketTags"] = `{"team":"object"}`
			})
		})

		t.Run(fmt.Sprintf("tag update replaces the tags of bucket %q", bucketName), func(t *testing.T) {
			requireTagsApplied(ctx, t, s3agent, bucketName, map[string]string{"team": "object"})
		})

		t.Run(fmt.Sprintf("remove obc %q bucketTags", obc1.Name), func(t *testing.T) {
			obc.Update(ctx, t, k8sh, ns.Name, obc1.Name, func(live *bktv1alpha1.ObjectBucketClaim) {
				live.Spec.AdditionalConfig = map[string]string{}
			})
		})

		t.Run(fmt.Sprintf("tags are removed from bucket %q", bucketName), func(t *testing.T) {
			wait4.RequireEventually(ctx, t, wait4.TimeoutShort, "bucket tags removed", func(ctx context.Context) error {
				_, err := s3agent.Client.GetBucketTagging(ctx, &s3.GetBucketTaggingInput{Bucket: &bucketName})
				if err == nil {
					return errors.New("bucket tags still present")
				}

				var apiErr smithy.APIError
				if errors.As(err, &apiErr) && apiErr.ErrorCode() == "NoSuchTagSet" {
					return nil
				}
				return err
			})
		})

		t.Run(fmt.Sprintf("delete obc %q", obc1.Name), func(t *testing.T) {
			obc.DeleteAndWait(ctx, t, k8sh, ns.Name, obc1.Name)
		})

		t.Run(fmt.Sprintf("no obc(s) in ns %q", ns.Name), func(t *testing.T) {
			list, err := obcClient.List(ctx, metav1.ListOptions{})
			require.NoError(t, err)
			assert.Len(t, list.Items, 0)
		})
	})
}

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

// Package secrets holds verification helpers for the Secret references that
// object CRDs publish in their status, shared by more than one object test
// package. Verification helpers for a different resource belong in a package
// named for that resource, not here.
package secrets

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	cephv1 "github.com/rook/rook/pkg/apis/ceph.rook.io/v1"
	"github.com/rook/rook/tests/framework/utils"
	"github.com/rook/rook/tests/integration/object/util/wait4"
)

// RequireStatusRefs runs a subtest named desc that waits for the status secret
// references returned by refsOf to match the expected secrets — their number,
// and each reference's Namespace, UID, and ResourceVersion against the live
// secret — and then asserts each ref via AssertRefs. Waiting on the number
// alone is not enough: after a Secret is updated in place, references from a
// previous reconcile already number correctly while still holding the old
// ResourceVersion. refsOf must tolerate an unpopulated status (return nil).
func RequireStatusRefs[T, L runtime.Object](
	t *testing.T,
	k8sh *utils.K8sHelper,
	client wait4.NamespacedWatcher[T, L],
	name, desc string,
	refsOf func(T) []cephv1.SecretReference,
	expected ...*corev1.Secret,
) {
	t.Helper()
	t.Run(desc, func(t *testing.T) {
		ctx := t.Context()
		live := wait4.RequireCondition(ctx, t, client, name, func(obj T) bool {
			refs := refsOf(obj)
			if len(refs) != len(expected) {
				t.Logf("waiting for status secret refs: have %d, want %d", len(refs), len(expected))
				return false
			}
			for _, secret := range expected {
				if err := checkSecretRef(ctx, k8sh, refs, secret); err != nil {
					t.Logf("waiting for status secret refs: %v", err)
					return false
				}
			}
			return true
		}, wait4.TimeoutShort)
		AssertRefs(ctx, t, k8sh, refsOf(live), expected...)
	})
}

// AssertRefs verifies that refs contains exactly one SecretReference per
// expected Secret and that each matches the live secret's Namespace, UID, and
// ResourceVersion. Live secrets are fetched from each expected secret's own
// namespace.
func AssertRefs(ctx context.Context, t *testing.T, k8sh *utils.K8sHelper, refs []cephv1.SecretReference, expected ...*corev1.Secret) {
	t.Helper()

	assert.Len(t, refs, len(expected))

	for _, secret := range expected {
		assert.NoError(t, checkSecretRef(ctx, k8sh, refs, secret), "secret %q", secret.Name)
	}
}

// checkSecretRef returns an error describing how the SecretReference for
// secret fails to match its live state — it must appear in refs and carry the
// live secret's Namespace, UID, and ResourceVersion — or nil when it matches.
// It is the shared core of RequireStatusRefs' wait, which retries while it
// returns an error, and AssertRefs, which reports the error.
func checkSecretRef(ctx context.Context, k8sh *utils.K8sHelper, refs []cephv1.SecretReference, secret *corev1.Secret) error {
	secretRef, err := findSecretRef(refs, secret.Name)
	if err != nil {
		return err
	}

	// fetch the live secret for Namespace, UID, and ResourceVersion
	liveSecret, err := k8sh.Clientset.CoreV1().Secrets(secret.Namespace).Get(ctx, secret.Name, metav1.GetOptions{})
	if err != nil {
		return err
	}

	if secretRef.Namespace != liveSecret.Namespace {
		return fmt.Errorf("secret %q: ref namespace %q does not match live %q", secret.Name, secretRef.Namespace, liveSecret.Namespace)
	}
	if secretRef.UID != liveSecret.UID {
		return fmt.Errorf("secret %q: ref UID %q does not match live %q", secret.Name, secretRef.UID, liveSecret.UID)
	}
	if secretRef.ResourceVersion != liveSecret.ResourceVersion {
		return fmt.Errorf("secret %q: ref resourceVersion %q does not match live %q", secret.Name, secretRef.ResourceVersion, liveSecret.ResourceVersion)
	}
	return nil
}

// findSecretRef returns the SecretReference for the named secret.
func findSecretRef(refs []cephv1.SecretReference, name string) (cephv1.SecretReference, error) {
	for _, ref := range refs {
		if ref.Name == name {
			return ref, nil
		}
	}
	return cephv1.SecretReference{}, fmt.Errorf("secretReference for secret %q not found", name)
}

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

package test

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	v1 "k8s.io/api/core/v1"
)

// AssertAllContainersRunAs asserts that every init container and container of the pod sets
// runAsUser and runAsGroup to id.
func AssertAllContainersRunAs(t *testing.T, spec v1.PodSpec, id int64) {
	t.Helper()
	for _, c := range slices.Concat(spec.InitContainers, spec.Containers) {
		if !assert.NotNil(t, c.SecurityContext, c.Name) {
			continue
		}
		if assert.NotNil(t, c.SecurityContext.RunAsUser, c.Name) {
			assert.Equal(t, id, *c.SecurityContext.RunAsUser, c.Name)
		}
		if assert.NotNil(t, c.SecurityContext.RunAsGroup, c.Name) {
			assert.Equal(t, id, *c.SecurityContext.RunAsGroup, c.Name)
		}
	}
}

// AssertNoContainerRunsAs asserts that no init container or container of the pod sets runAsUser
// to id.
func AssertNoContainerRunsAs(t *testing.T, spec v1.PodSpec, id int64) {
	t.Helper()
	for _, c := range slices.Concat(spec.InitContainers, spec.Containers) {
		if c.SecurityContext != nil && c.SecurityContext.RunAsUser != nil {
			assert.NotEqual(t, id, *c.SecurityContext.RunAsUser, c.Name)
		}
	}
}

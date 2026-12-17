/*
Copyright 2020 The Rook Authors. All rights reserved.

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

package v1

import (
	"testing"

	"github.com/stretchr/testify/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestValidatePoolSpec(t *testing.T) {
	p := &CephBlockPool{
		ObjectMeta: metav1.ObjectMeta{
			Name: "ec-pool",
		},
		Spec: NamedBlockPoolSpec{
			PoolSpec: PoolSpec{
				ErasureCoded: ErasureCodedSpec{
					CodingChunks: 1,
					DataChunks:   2,
				},
			},
		},
	}
	err := validatePoolSpec(p.ToNamedPoolSpec())
	assert.NoError(t, err)

	p.Spec.ErasureCoded.DataChunks = 1
	err = validatePoolSpec(p.ToNamedPoolSpec())
	assert.Error(t, err)

	// an erasure code technique can't be combined with a replicated pool
	p.Spec.ErasureCoded = ErasureCodedSpec{Technique: "cauchy"}
	p.Spec.Replicated = ReplicatedSpec{Size: 3}
	err = validatePoolSpec(p.ToNamedPoolSpec())
	assert.EqualError(t, err, "invalid pool spec: both erasurecoded and replicated fields cannot be set at the same time")
}

func TestValidateCephBlockPoolBuiltInPool(t *testing.T) {
	p := &CephBlockPool{
		ObjectMeta: metav1.ObjectMeta{Name: "my-pool"},
		Spec: NamedBlockPoolSpec{
			Name: ".mgr",
			PoolSpec: PoolSpec{
				ErasureCoded: ErasureCodedSpec{CodingChunks: 1, DataChunks: 2},
			},
		},
	}

	err := ValidateCephBlockPool(p)
	assert.EqualError(t, err, `invalid CephBlockPool spec: ceph built-in pool ".mgr" cannot be erasure coded`)
}

func TestIsZoneLocal(t *testing.T) {
	p := &PoolSpec{}
	assert.False(t, p.IsZoneLocal())

	p.Zone = "zone-b"
	assert.True(t, p.IsZoneLocal())
}

func TestIsValidDataZone(t *testing.T) {
	nonStretch := &ClusterSpec{}
	assert.False(t, nonStretch.IsValidDataZone("zone-b"))

	stretch := &ClusterSpec{
		Mon: MonSpec{
			StretchCluster: &StretchClusterSpec{
				Zones: []MonZoneSpec{
					{Name: "zone-b", Arbiter: false},
					{Name: "zone-c", Arbiter: false},
					{Name: "zone-a", Arbiter: true},
				},
			},
		},
	}
	assert.True(t, stretch.IsValidDataZone("zone-b"))
	assert.True(t, stretch.IsValidDataZone("zone-c"))
	assert.False(t, stretch.IsValidDataZone("zone-a"), "arbiter zone should not be valid")
	assert.False(t, stretch.IsValidDataZone("nonexistent"))
}

func TestMirroringSpec_SnapshotSchedulesEnabled(t *testing.T) {
	type fields struct {
		Enabled           bool
		Mode              string
		SnapshotSchedules []SnapshotScheduleSpec
	}
	tests := []struct {
		name   string
		fields fields
		want   bool
	}{
		{"disabled", fields{Enabled: true, Mode: "pool", SnapshotSchedules: []SnapshotScheduleSpec{}}, false},
		{"enabled", fields{Enabled: true, Mode: "pool", SnapshotSchedules: []SnapshotScheduleSpec{{Interval: "2d"}}}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := &MirroringSpec{
				Enabled:           tt.fields.Enabled,
				Mode:              tt.fields.Mode,
				SnapshotSchedules: tt.fields.SnapshotSchedules,
			}
			if got := p.SnapshotSchedulesEnabled(); got != tt.want {
				t.Errorf("MirroringSpec.SnapshotSchedulesEnabled() = %v, want %v", got, tt.want)
			}
		})
	}
}

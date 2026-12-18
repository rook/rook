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

package zonepools

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	rgw "github.com/rook/rook/pkg/operator/ceph/object"
	"github.com/rook/rook/tests/framework/utils"
	"github.com/rook/rook/tests/integration/object/util/sharedstore"
)

const dedupPoolField = "dedup_pool"

// TestZonePools is a canary against the shared store's zone. It asserts every
// *_pool field RGW writes into zone.json is known to Rook: mapped by its
// zonePoolNSSuffix map, or dedup_pool, which Rook deliberately leaves on a pool
// of its own. A pool field introduced by a newer Ceph version that Rook does
// not yet map would otherwise silently spawn ghost default pools when shared
// pools are configured — which is exactly the shared store's configuration.
//
// It also asserts dedup_pool is not on a pool that holds other zone data: a
// dedup run deletes the whole pool dedup_pool names, whatever its namespace.
func TestZonePools(t *testing.T, k8sh *utils.K8sHelper, store *sharedstore.Sharedstore) {
	var (
		name = store.ObjectStore().Name
		ns   = store.ObjectStore().Namespace
	)

	t.Run("zone.json pool field coverage", func(t *testing.T) {
		output, err := store.Installer().Execute("radosgw-admin",
			[]string{"zone", "get", fmt.Sprintf("--rgw-zone=%s", name), fmt.Sprintf("--rgw-realm=%s", name)}, ns)
		// the zone document carries the realm system user's live S3 credentials, and a failure
		// here prints into a public CI log
		require.NoError(t, err, "failed to get zone config; output: %s", rgw.RedactZoneJSON(output))
		require.NotEmpty(t, output, "zone config is empty")

		var zoneConfig map[string]any
		err = json.Unmarshal([]byte(output), &zoneConfig)
		require.NoError(t, err, "failed to parse zone config JSON; output: %s", rgw.RedactZoneJSON(output))

		t.Run("every pool field is known to Rook", func(t *testing.T) {
			knownPools := rgw.ZoneJsonPoolKeys()
			for field, val := range zoneConfig {
				if _, ok := val.(string); !ok {
					continue
				}
				if !strings.HasSuffix(field, "_pool") {
					continue
				}
				assert.Contains(t, knownPools, field,
					"RGW zone.json contains unknown pool field %q — add it to zonePoolNSSuffix in pkg/operator/ceph/object/objectstore.go", field)
			}
		})

		t.Run("dedup_pool is not on a pool holding other zone data", func(t *testing.T) {
			dedupPool, ok := zoneConfig[dedupPoolField].(string)
			if !ok {
				t.Skip("this Ceph version's zone has no dedup_pool")
			}
			pool, _, _ := strings.Cut(dedupPool, ":")
			otherPools := zoneDataPools(zoneConfig)
			require.NotEmpty(t, otherPools, "zone.json references no pools besides dedup_pool")

			where, shared := otherPools[pool]
			assert.False(t, shared,
				"zone dedup_pool %q is on pool %q, which %s also uses and a dedup run would delete — keep dedup_pool out of zonePoolNSSuffix; see unshareDedupPool in pkg/operator/ceph/object/objectstore.go",
				dedupPool, pool, where)
		})
	})
}

// zoneDataPools maps each pool, RADOS namespace stripped, that the zone's other *_pool fields and
// its placement_pools reference to the first field found referencing it.
func zoneDataPools(zone map[string]any) map[string]string {
	pools := map[string]string{}
	add := func(namespaced any, where string) {
		s, ok := namespaced.(string)
		if !ok || s == "" {
			return
		}
		pool, _, _ := strings.Cut(s, ":")
		if _, seen := pools[pool]; !seen {
			pools[pool] = where
		}
	}

	for field, val := range zone {
		if field != dedupPoolField && strings.HasSuffix(field, "_pool") {
			add(val, field)
		}
	}

	placements, _ := zone["placement_pools"].([]any)
	for _, p := range placements {
		placement, _ := p.(map[string]any)
		key, _ := placement["key"].(string)
		val, _ := placement["val"].(map[string]any)
		add(val["index_pool"], fmt.Sprintf("placement %q index_pool", key))
		add(val["data_extra_pool"], fmt.Sprintf("placement %q data_extra_pool", key))
		storageClasses, _ := val["storage_classes"].(map[string]any)
		for sc, scVal := range storageClasses {
			scObj, _ := scVal.(map[string]any)
			add(scObj["data_pool"], fmt.Sprintf("placement %q storage class %q data_pool", key, sc))
		}
	}
	return pools
}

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

package installer

import (
	"encoding/json"

	"github.com/pkg/errors"
)

// StaleKeystonePassword is the rgw_keystone_admin_password that the keystone suite stores in a
// gateway's section of the mon config store before it creates the object store, as the Rook
// versions that stored the password there left it. It is no Secret's value, and it has the shape
// of a placeholder, which the leak guard's generic-password rule ignores, so the lines that RGW and
// the mon print with it fail no test (TestStaleKeystonePasswordIsNoLeak).
const StaleKeystonePassword = "<stale-keystone-password>" //nolint:gosec // a fixture that is no credential

// UnmaskedMonConfig returns the options that the output of "ceph config dump --format json" holds
// in the section without a mask, by name. Its errors never include the output, which holds the
// cluster's configuration.
func UnmaskedMonConfig(dump, section string) (map[string]string, error) {
	var entries []struct {
		Section string `json:"section"`
		Name    string `json:"name"`
		Value   string `json:"value"`
		Mask    string `json:"mask"`
	}
	if json.Unmarshal([]byte(dump), &entries) != nil {
		return nil, errors.New("failed to parse the dump of the mon config store")
	}
	options := map[string]string{}
	for _, e := range entries {
		if e.Section == section && e.Mask == "" {
			options[e.Name] = e.Value
		}
	}
	return options, nil
}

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
// versions that stored the password there left it. RGW logs it when it applies the option and when
// Rook removes it, so it must fail no test: it is no Secret's value, and it has the shape of a
// placeholder, which the leak guard's generic-password rule ignores, so the lines with it trip none
// of the guard's pattern rules (TestStaleKeystonePasswordIsNoLeak).
const StaleKeystonePassword = "<stale-keystone-password>" //nolint:gosec // a fixture that is no credential

// KeystonePasswordPathFlag is the flag with which Rook gives the gateways of a keystone-enabled
// object store the path of the keystone admin password file it mounts.
const KeystonePasswordPathFlag = "--rgw-keystone-admin-password-path=/etc/ceph/keystone/password" //nolint:gosec // a file path, not a credential

// MonConfigEntry is an entry of the output of "ceph config dump --format json", less its value,
// which may be a credential.
type MonConfigEntry struct {
	Section string `json:"section"`
	Name    string `json:"name"`
	Mask    string `json:"mask"`
}

// ParseMonConfigDump returns the entries of the output of "ceph config dump --format json". Its
// error never includes the output, which holds the cluster's configuration.
func ParseMonConfigDump(dump string) ([]MonConfigEntry, error) {
	var entries []MonConfigEntry
	if json.Unmarshal([]byte(dump), &entries) != nil {
		return nil, errors.New("failed to parse the dump of the mon config store")
	}
	return entries, nil
}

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
	"crypto/sha256"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rook/rook/tests/framework/leakguard"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// keystonePasswordLines are the lines that RGW and the mon print with a keystone admin password
// that a test stores with "ceph config set", with VALUE in its place: RGW's recent events, which a
// dump writes to its log, when it receives the option from the mon config store and when the
// option is removed, and the mon's audit of the command.
var keystonePasswordLines = []string{
	`debug  -1845> 2026-11-21T16:04:08.899+0000 7f8ed96be980 10 set_mon_vals rgw_keystone_admin_password = VALUE`,
	`debug   -138> 2026-11-21T16:05:15.472+0000 7f8cc143e640 10 operator() rgw_keystone_admin_password cleared (was VALUE)`,
	`debug 2026-11-21T16:03:59.120+0000 7f2a1c9fe640  0 log_channel(audit) log [INF] : from='client.? 10.244.0.12:0/3254761923' entity='client.admin' cmd=[{"prefix": "config set", "who": "client.rgw.default.a", "name": "rgw_keystone_admin_password", "value": "VALUE"}]: dispatch`,
	`debug 2026-11-21T16:03:59.131+0000 7f2a1f203640  0 log_channel(audit) log [INF] : from='client.? 10.244.0.12:0/3254761923' entity='client.admin' cmd='[{"prefix": "config set", "who": "client.rgw.default.a", "name": "rgw_keystone_admin_password", "value": "VALUE"}]': finished`,
	`cluster 2026-11-21T16:03:59.120+0000 mon.a (mon.0) 812 : audit [INF] from='client.? 10.244.0.12:0/3254761923' entity='client.admin' cmd=[{"prefix":"config set","who":"client.rgw.default.a","name":"rgw_keystone_admin_password","value":"VALUE"}]: dispatch`,
}

// scanLines returns the leak guard's pattern findings in lines.
func scanLines(t *testing.T, lines ...string) []leakguard.Finding {
	t.Helper()
	path := filepath.Join(t.TempDir(), "capture.txt")
	require.NoError(t, os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600))

	d, err := leakguard.NewBetterleaks()
	require.NoError(t, err)
	findings, err := d.ScanFile(path, "capture.txt")
	require.NoError(t, err)
	return findings
}

// scanKeystonePasswordLines returns the leak guard's pattern findings in keystonePasswordLines,
// with password in place of VALUE.
func scanKeystonePasswordLines(t *testing.T, password string) []leakguard.Finding {
	t.Helper()
	lines := make([]string, 0, len(keystonePasswordLines))
	for _, line := range keystonePasswordLines {
		lines = append(lines, strings.ReplaceAll(line, "VALUE", password))
	}
	return scanLines(t, lines...)
}

func TestStaleKeystonePasswordIsNoLeak(t *testing.T) {
	assert.Empty(t, scanKeystonePasswordLines(t, StaleKeystonePassword))
}

// A password of a real one's shape is found in the same lines, so the lines are of a shape the
// guard scans.
func TestKeystonePasswordLinesAreScanned(t *testing.T) {
	sum := sha256.Sum256([]byte("a keystone admin password"))
	realShape := base64.RawURLEncoding.EncodeToString(sum[:18])
	assert.NotEmpty(t, scanKeystonePasswordLines(t, realShape))
}

// The leak guard records each argument of a container in a pod spec on a line of its own.
func TestKeystonePasswordPathFlagIsNoLeak(t *testing.T) {
	assert.Empty(t, scanLines(t, "containers.rgw.args[20]: "+KeystonePasswordPathFlag))
}

func TestParseMonConfigDump(t *testing.T) {
	const dump = `[
		{"section":"global","name":"rgw_keystone_admin_password","value":"in-global","level":"advanced","can_update_at_runtime":true,"mask":""},
		{"section":"client.rgw.default.a","name":"rgw_keystone_admin_password","value":"on-one-host","level":"advanced","can_update_at_runtime":true,"mask":"host:node-1","location_type":"host","location_value":"node-1"},
		{"section":"client.rgw.default.a","name":"rgw_zone","value":"default","level":"advanced","can_update_at_runtime":true,"mask":""}
	]`

	entries, err := ParseMonConfigDump(dump)
	require.NoError(t, err)
	assert.Equal(t, []MonConfigEntry{
		{Section: "global", Name: "rgw_keystone_admin_password"},
		{Section: "client.rgw.default.a", Name: "rgw_keystone_admin_password", Mask: "host:node-1"},
		{Section: "client.rgw.default.a", Name: "rgw_zone"},
	}, entries)

	_, err = ParseMonConfigDump(`[{"section":"client.rgw.default.a","value":"`)
	assert.EqualError(t, err, "failed to parse the dump of the mon config store")
}

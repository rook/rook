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

package sys

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/pkg/errors"
	exectest "github.com/rook/rook/pkg/util/exec/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// useCephVolumeLogDir points CephVolumeLogDir at a directory that does not exist yet, for the
// duration of the test.
func useCephVolumeLogDir(t *testing.T) string {
	t.Helper()

	orig := CephVolumeLogDir
	CephVolumeLogDir = filepath.Join(t.TempDir(), "ceph-log")
	t.Cleanup(func() { CephVolumeLogDir = orig })
	return CephVolumeLogDir
}

func TestCephVolumeArgs(t *testing.T) {
	logDir := useCephVolumeLogDir(t)

	args, err := CephVolumeArgs("raw", "list", "--format", "json")
	require.NoError(t, err)

	assert.Equal(t, []string{"--log-path", logDir, "raw", "list", "--format", "json"}, args)
	assert.Equal(t, filepath.Join(logDir, "ceph-volume.log"), CephVolumeLogFile())
	fi, err := os.Stat(logDir)
	require.NoError(t, err)
	assert.True(t, fi.IsDir())
	assert.Equal(t, os.FileMode(0o700), fi.Mode().Perm())
}

func TestCheckIfDeviceAvailableLogsCephVolumeToItsLogDir(t *testing.T) {
	tests := []struct {
		name       string
		deviceType string
		output     string
	}{
		// a disk is checked with "ceph-volume inventory"
		{name: "disk", deviceType: DiskType, output: `{"path": "/dev/sdb", "available": true}`},
		// a logical volume is checked with "ceph-volume lvm list"
		{name: "logical volume", deviceType: LVMType, output: `{}`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			logDir := useCephVolumeLogDir(t)

			var cephVolumeArgs [][]string
			executor := &exectest.MockExecutor{
				MockExecuteCommandWithOutput: func(command string, args ...string) (string, error) {
					switch command {
					case "lsblk":
						return `TYPE="` + tc.deviceType + `"`, nil
					case "dmsetup":
						return "vg1:lv1:", nil
					case "ceph-volume":
						cephVolumeArgs = append(cephVolumeArgs, args)
						return tc.output, nil
					}
					return "", errors.Errorf("unknown command %s %v", command, args)
				},
			}

			available, _, err := CheckIfDeviceAvailable(executor, "/dev/sdb", false)
			require.NoError(t, err)

			assert.True(t, available)
			require.Len(t, cephVolumeArgs, 1)
			assert.Equal(t, []string{"--log-path", logDir}, cephVolumeArgs[0][:2])
		})
	}
}

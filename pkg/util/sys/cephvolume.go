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

	"github.com/pkg/errors"
)

// CephVolumeLogName is the name of the log file that ceph-volume writes in its log directory.
const CephVolumeLogName = "ceph-volume.log"

// CephVolumeLogDir is the log directory of every ceph-volume call that the rook binary makes: a
// private directory in the container's own filesystem, rather than the Ceph log directory on the
// host. It is a variable so that tests can move it.
var CephVolumeLogDir = filepath.Join(os.TempDir(), "ceph-log")

// CephVolumeLogFile returns the path of the log that ceph-volume writes in CephVolumeLogDir.
func CephVolumeLogFile() string {
	return filepath.Join(CephVolumeLogDir, CephVolumeLogName)
}

// CephVolumeArgs returns the arguments that run ceph-volume with args and its log in
// CephVolumeLogDir, which it creates if it does not exist yet.
func CephVolumeArgs(args ...string) ([]string, error) {
	if err := os.MkdirAll(CephVolumeLogDir, 0o700); err != nil {
		return nil, errors.Wrapf(err, "failed to create the ceph-volume log directory %q", CephVolumeLogDir)
	}

	return append([]string{"--log-path", CephVolumeLogDir}, args...), nil
}

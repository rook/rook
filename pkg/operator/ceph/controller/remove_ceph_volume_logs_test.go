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

package controller

import (
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"

	opconfig "github.com/rook/rook/pkg/operator/ceph/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
)

func TestRemoveCephVolumeLogsInitContainer(t *testing.T) {
	dpm := opconfig.NewDatalessDaemonDataPathMap("rook-ceph", "/var/lib/rook")
	resources := v1.ResourceRequirements{Limits: v1.ResourceList{v1.ResourceMemory: resource.MustParse("64Mi")}}

	container := RemoveCephVolumeLogsInitContainer(*dpm, "quay.io/ceph/ceph:v20", v1.PullIfNotPresent, resources)

	assert.Equal(t, RemoveCephVolumeLogsInitContainerName, container.Name)
	assert.Equal(t, "quay.io/ceph/ceph:v20", container.Image)
	assert.Equal(t, v1.PullIfNotPresent, container.ImagePullPolicy)
	assert.Equal(t, resources, container.Resources)
	assert.Equal(t, []string{"/bin/bash", "-c", removeCephVolumeLogsScript, RemoveCephVolumeLogsInitContainerName, "/var/log/ceph"}, container.Command)
	// only the log directory, which is the volume DaemonVolumesBase gives the host log path
	assert.Equal(t, []v1.VolumeMount{{Name: logVolumeName, MountPath: "/var/log/ceph"}}, container.VolumeMounts)
	hostLogPaths := map[string]string{}
	for _, v := range DaemonVolumesBase(dpm, "", "/var/lib/rook") {
		if v.HostPath != nil {
			hostLogPaths[v.Name] = v.HostPath.Path
		}
	}
	assert.Equal(t, "/var/lib/rook/rook-ceph/log", hostLogPaths[logVolumeName])

	t.Run("runs as root, privileged only where host paths require it", func(t *testing.T) {
		t.Setenv("ROOK_HOSTPATH_REQUIRES_PRIVILEGED", "false")
		container := RemoveCephVolumeLogsInitContainer(*dpm, "quay.io/ceph/ceph:v20", v1.PullIfNotPresent, resources)
		require.NotNil(t, container.SecurityContext)
		assert.Equal(t, RootContainerSecurityContext(), container.SecurityContext)
		assert.Equal(t, int64(0), *container.SecurityContext.RunAsUser)
		assert.False(t, *container.SecurityContext.Privileged)

		t.Setenv("ROOK_HOSTPATH_REQUIRES_PRIVILEGED", "true")
		container = RemoveCephVolumeLogsInitContainer(*dpm, "quay.io/ceph/ceph:v20", v1.PullIfNotPresent, resources)
		require.NotNil(t, container.SecurityContext)
		assert.True(t, *container.SecurityContext.Privileged)
	})
}

func TestDaemonRemoveCephVolumeLogsInitContainer(t *testing.T) {
	dpm := opconfig.NewDatalessDaemonDataPathMap("rook-ceph", "/var/lib/rook")

	t.Run("runs as root by default", func(t *testing.T) {
		container := DaemonRemoveCephVolumeLogsInitContainer(*dpm, "quay.io/ceph/ceph:v20", v1.PullIfNotPresent, v1.ResourceRequirements{})
		assert.Equal(t, RemoveCephVolumeLogsInitContainer(*dpm, "quay.io/ceph/ceph:v20", v1.PullIfNotPresent, v1.ResourceRequirements{}), container)
	})

	t.Run("runs as the ceph user when daemons do", func(t *testing.T) {
		t.Setenv("ROOK_CEPH_DAEMONS_RUN_AS_CEPH_USER", "true")
		container := DaemonRemoveCephVolumeLogsInitContainer(*dpm, "quay.io/ceph/ceph:v20", v1.PullIfNotPresent, v1.ResourceRequirements{})
		assert.Equal(t, CephSecurityContext(), container.SecurityContext)
		assert.Equal(t, CephUserID, *container.SecurityContext.RunAsUser)
		assert.Equal(t, CephUserID, *container.SecurityContext.RunAsGroup)
		root := RemoveCephVolumeLogsInitContainer(*dpm, "quay.io/ceph/ceph:v20", v1.PullIfNotPresent, v1.ResourceRequirements{})
		root.SecurityContext = container.SecurityContext
		assert.Equal(t, root, container)
	})
}

func TestRemoveCephVolumeLogsScript(t *testing.T) {
	// runScript runs the init container's command twice, its log directory replaced by logDir and
	// with only the commands it needs on PATH
	runScript := func(t *testing.T, logDir string) {
		t.Helper()

		bash, err := exec.LookPath("bash")
		if err != nil {
			t.Skip("bash is required to run the script")
		}
		bin := t.TempDir()
		for _, name := range []string{"find", "rmdir", "xargs"} {
			p, err := exec.LookPath(name)
			if err != nil {
				t.Skipf("%s is required to run the script", name)
			}
			require.NoError(t, os.Symlink(p, filepath.Join(bin, name)))
		}
		container := RemoveCephVolumeLogsInitContainer(*opconfig.NewDatalessDaemonDataPathMap("rook-ceph", "/var/lib/rook"), "", "", v1.ResourceRequirements{})
		require.Len(t, container.Command, 5)
		require.Equal(t, "/bin/bash", container.Command[0])
		args := slices.Concat(container.Command[1:4], []string{logDir})

		for range 2 {
			cmd := exec.CommandContext(t.Context(), bash, args...)
			cmd.Env = []string{"PATH=" + bin}
			out, err := cmd.CombinedOutput()
			t.Logf("script exited with %v:\n%s", err, out)
			require.NoError(t, err)
		}
	}

	t.Run("removes only the old ceph-volume logs", func(t *testing.T) {
		logDir := t.TempDir()
		write := func(t *testing.T, name string) {
			t.Helper()

			p := filepath.Join(logDir, name)
			require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o750))
			require.NoError(t, os.WriteFile(p, []byte("log\n"), 0o600))
		}
		// the node's ceph-volume log, and the ones of two PVCs prepared on the node
		write(t, "ceph-volume.log")
		write(t, "set1-data-0abcd/ceph-volume.log")
		write(t, "set1-data-1efgh/ceph-volume.log")
		// everything else stays: a file next to a PVC's log, the other daemons' logs, a log further
		// down, a directory where a log would be, a directory with no log in it, and links
		write(t, "set1-data-1efgh/other.log")
		write(t, "ceph-osd.0.log")
		write(t, "a/b/ceph-volume.log")
		require.NoError(t, os.MkdirAll(filepath.Join(logDir, "c", "ceph-volume.log"), 0o750))
		require.NoError(t, os.Mkdir(filepath.Join(logDir, "empty"), 0o750))
		outside := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(outside, "ceph-volume.log"), []byte("log\n"), 0o600))
		require.NoError(t, os.Symlink(outside, filepath.Join(logDir, "link")))
		require.NoError(t, os.Mkdir(filepath.Join(logDir, "set1-data-2ijkl"), 0o750))
		require.NoError(t, os.Symlink(filepath.Join(outside, "ceph-volume.log"), filepath.Join(logDir, "set1-data-2ijkl", "ceph-volume.log")))

		runScript(t, logDir)

		var paths []string
		require.NoError(t, filepath.WalkDir(logDir, func(p string, _ fs.DirEntry, err error) error {
			if err != nil || p == logDir {
				return err
			}
			rel, err := filepath.Rel(logDir, p)
			paths = append(paths, rel)
			return err
		}))
		assert.ElementsMatch(t, []string{
			"a", "a/b", "a/b/ceph-volume.log",
			"c", "c/ceph-volume.log",
			"ceph-osd.0.log",
			"empty", "link",
			"set1-data-1efgh", "set1-data-1efgh/other.log",
			"set1-data-2ijkl", "set1-data-2ijkl/ceph-volume.log",
		}, paths)
		assert.FileExists(t, filepath.Join(outside, "ceph-volume.log"))
	})

	t.Run("neither removes nor follows a link in place of the log", func(t *testing.T) {
		logDir := t.TempDir()
		target := filepath.Join(t.TempDir(), "target")
		require.NoError(t, os.WriteFile(target, []byte("log\n"), 0o600))
		link := filepath.Join(logDir, "ceph-volume.log")
		require.NoError(t, os.Symlink(target, link))

		runScript(t, logDir)

		fi, err := os.Lstat(link)
		require.NoError(t, err)
		assert.Equal(t, os.ModeSymlink, fi.Mode().Type())
		assert.FileExists(t, target)
	})

	t.Run("succeeds without a log directory", func(t *testing.T) {
		runScript(t, filepath.Join(t.TempDir(), "missing"))
	})
}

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

package object

import (
	"bytes"
	"context"
	"io"
	"maps"
	"os"
	osexec "os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/coreos/pkg/capnslog"
	"github.com/pkg/errors"
	cephv1 "github.com/rook/rook/pkg/apis/ceph.rook.io/v1"
	"github.com/rook/rook/pkg/clusterd"
	"github.com/rook/rook/pkg/daemon/ceph/client"
	"github.com/rook/rook/pkg/util/exec"
	exectest "github.com/rook/rook/pkg/util/exec/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	clientexec "k8s.io/client-go/util/exec"
)

// excerpts of `radosgw-admin --help` without and with https://github.com/ceph/ceph/pull/71138
const (
	usageWithoutKeyFiles = `usage: radosgw-admin <cmd> [options...]
   --access-key=<key>                S3 access key
   --email=<email>                   user's email address
   --secret/--secret-key=<key>       specify secret key
`
	usageWithKeyFiles = `usage: radosgw-admin <cmd> [options...]
   --access-key=<key>                S3 access key
   --access-key-file=<path>          file containing the S3 access key
   --email=<email>                   user's email address
   --secret/--secret-key=<key>       specify secret key
   --secret-file/--secret-key-file=<path>
                                     file containing the secret key
`
)

const (
	fakeAccessKey = "FAKEACCESSKEY0000001"
	//nolint:gosec // a placeholder, not a credential
	fakeSecretKey = "fakeSecretKey0000000000000000000000000001"

	keyTestNamespace = "my-cluster"
	keyTestRealm     = "realm-a"
)

// forgetKeyFileSupport makes the next command probe the operator's radosgw-admin again, and does
// the same after the test.
func forgetKeyFileSupport(t *testing.T) {
	forget := func() {
		keyFileSupport.Lock()
		defer keyFileSupport.Unlock()
		keyFileSupport.known, keyFileSupport.supported = false, false
	}
	forget()
	t.Cleanup(forget)
}

// countKeyFileWrites counts the key files written in the operator.
func countKeyFileWrites(t *testing.T) *int {
	writes := 0
	previous := writeKeyFile
	writeKeyFile = func(name string, data []byte, perm os.FileMode) error {
		writes++
		return previous(name, data, perm)
	}
	t.Cleanup(func() { writeKeyFile = previous })
	return &writes
}

// keyFile is a key file as radosgw-admin found it when it ran.
type keyFile struct {
	content string
	mode    os.FileMode
	dirMode os.FileMode
	err     error
}

// keyFileArgs returns the files that args name with a key file flag, by flag.
func keyFileArgs(args []string) map[string]string {
	files := map[string]string{}
	for _, arg := range args {
		for _, flag := range []string{accessKeyFileFlag, secretKeyFileFlag} {
			if file, ok := strings.CutPrefix(arg, flag+"="); ok {
				files[flag] = file
			}
		}
	}
	return files
}

// localRadosgwAdmin stands in for the radosgw-admin in the operator's image. It answers --help
// with usage, or with helpErr, and records every other command along with each key file that
// command names, as the file was when the command ran.
type localRadosgwAdmin struct {
	usage    string
	helpErr  error
	respond  func(args []string) (string, error)
	probes   int
	commands [][]string
	keyFiles map[string]keyFile
}

func (r *localRadosgwAdmin) executor() *exectest.MockExecutor {
	r.keyFiles = map[string]keyFile{}
	return &exectest.MockExecutor{
		MockExecuteCommandWithTimeout: func(_ time.Duration, command string, args ...string) (string, error) {
			if command != "radosgw-admin" {
				return "", errors.Errorf("unexpected command %q", command)
			}
			if args[0] == "--help" {
				r.probes++
				return r.usage, r.helpErr
			}
			r.commands = append(r.commands, args)
			for _, file := range keyFileArgs(args) {
				r.keyFiles[file] = readLocalKeyFile(file)
			}
			return r.respond(args)
		},
	}
}

func readLocalKeyFile(file string) keyFile {
	content, err := os.ReadFile(file)
	if err != nil {
		return keyFile{err: err}
	}
	info, err := os.Stat(file)
	if err != nil {
		return keyFile{err: err}
	}
	dirInfo, err := os.Stat(filepath.Dir(file))
	if err != nil {
		return keyFile{err: err}
	}
	return keyFile{content: string(content), mode: info.Mode().Perm(), dirMode: dirInfo.Mode().Perm()}
}

// stdinCommand is a command run in the cmd-proxy container with stdin.
type stdinCommand struct {
	command []string
	stdin   string
}

// fakeCmdProxy stands in for the exec into the cmd-proxy container under Multus.
type fakeCmdProxy struct {
	respond func(args []string) (string, error)
	// commands are those run without stdin, and stdinCommands those run with it
	commands      [][]string
	stdinCommands []stdinCommand
	unexpected    [][]string
}

func newFakeCmdProxy(t *testing.T, respond func(args []string) (string, error)) *fakeCmdProxy {
	proxy := &fakeCmdProxy{respond: respond}
	previous := cmdProxyExecutorFor
	cmdProxyExecutorFor = func(*Context) cmdProxyExecutor { return proxy }
	t.Cleanup(func() { cmdProxyExecutorFor = previous })
	return proxy
}

func (p *fakeCmdProxy) ExecCommandInContainerWithFullOutput(_ context.Context, _, _, _ string, cmd ...string) (string, string, error) {
	p.unexpected = append(p.unexpected, cmd)
	return "", "", nil
}

func (p *fakeCmdProxy) ExecCommandInContainerWithFullOutputWithTimeout(_ context.Context, _, _, _ string, _ time.Duration, cmd ...string) (string, string, error) {
	p.commands = append(p.commands, cmd)
	output, err := p.respond(cmd[1:])
	return output, "", err
}

func (p *fakeCmdProxy) ExecCommandInContainerWithStdinWithTimeout(_ context.Context, _, _, _ string, _ time.Duration, stdin io.Reader, cmd ...string) (string, string, error) {
	content, err := io.ReadAll(stdin)
	if err != nil {
		return "", "", err
	}
	p.stdinCommands = append(p.stdinCommands, stdinCommand{command: cmd, stdin: string(content)})
	output, err := p.respond(cmd[slices.Index(cmd, "--")+1:])
	return output, "", err
}

func (p *fakeCmdProxy) CopyLocalFileToContainer(_ context.Context, _, _, _ string, srcPath, dstPath string) error {
	p.unexpected = append(p.unexpected, []string{"copy", srcPath, dstPath})
	return nil
}

// useTempDir points the key files at a directory of the test's own.
func useTempDir(t *testing.T) string {
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	return dir
}

func assertEmptyDir(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	assert.Empty(t, entries)
}

func newKeyTestContext(t *testing.T, executor exec.Executor, realmKeys ...string) *Context {
	accessKey, secretKey := fakeAccessKey, fakeSecretKey
	if len(realmKeys) == 2 {
		accessKey, secretKey = realmKeys[0], realmKeys[1]
	}
	secret := &v1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: keyTestNamespace, Name: keyTestRealm + "-keys"},
		Data: map[string][]byte{
			AccessKeyName: []byte(accessKey),
			SecretKeyName: []byte(secretKey),
		},
	}
	clusterdContext := &clusterd.Context{Executor: executor, Clientset: k8sfake.NewClientset(secret)}
	clusterInfo := &client.ClusterInfo{Namespace: keyTestNamespace, Context: t.Context()}

	c := NewContext(clusterdContext, clusterInfo, "my-store")
	c.Realm = keyTestRealm
	c.ZoneGroup = "zonegroup-a"
	c.Zone = "zone-a"
	return c
}

func newMultusKeyTestContext(t *testing.T, realmKeys ...string) *Context {
	c := newKeyTestContext(t, &exectest.MockExecutor{
		MockExecuteCommandWithTimeout: func(_ time.Duration, command string, args ...string) (string, error) {
			t.Errorf("%s %v ran in the operator rather than the cmd-proxy container", command, args)
			return "", errors.New("unexpected")
		},
	}, realmKeys...)
	c.clusterInfo.NetworkSpec = cephv1.NetworkSpec{Provider: "multus"}
	return c
}

// respondToUserCommands answers `user info` as for a user that does not exist, and `user create`
// with the created user.
func respondToUserCommands(args []string) (string, error) {
	if args[0] == "user" && args[1] == "info" {
		return "", clientexec.CodeExitError{Err: errors.New("user not found"), Code: int(syscall.EINVAL)}
	}
	if args[0] == "user" && args[1] == "create" {
		return dashboardAdminCreateJSON, nil
	}
	return "", errors.Errorf("unexpected radosgw-admin command %v", args)
}

func failUserCreate(args []string) (string, error) {
	if args[0] == "user" && args[1] == "create" {
		// an exit code other than EIO, so that it is not retried as a FIFO file I/O error
		return "", errors.New("command terminated with exit code 1")
	}
	return respondToUserCommands(args)
}

func dashboardUser(accessKey, secretKey *string) ObjectUser {
	return ObjectUser{
		UserID:      DashboardUser,
		DisplayName: &DashboardUser,
		SystemUser:  true,
		AccessKey:   accessKey,
		SecretKey:   secretKey,
	}
}

func dashboardUserWithKeys() ObjectUser {
	accessKey, secretKey := fakeAccessKey, fakeSecretKey
	return dashboardUser(&accessKey, &secretKey)
}

// userCreateArgs are the arguments `user create` is given for the dashboard user, with the keys
// given inline as they always were.
func userCreateArgs(user ObjectUser) []string {
	args := []string{"user", "create", "--uid", DashboardUser, "--display-name", DashboardUser, "--system"}
	if user.AccessKey != nil {
		args = append(args, "--access-key", *user.AccessKey)
	}
	if user.SecretKey != nil {
		args = append(args, "--secret", *user.SecretKey)
	}
	return append(args, "--yes-i-really-mean-it")
}

// systemUserCreateArgs are the arguments `user create` is given for the realm system user, with the
// keys given inline as they always were.
func systemUserCreateArgs(accessKey, secretKey string) []string {
	return []string{
		"user", "create", "--rgw-realm=realm-a", "--rgw-zonegroup=zonegroup-a", "--rgw-zone=zone-a",
		"--uid=realm-a-system-user", "--display-name=realm-a.user",
		"--access-key=" + accessKey, "--secret-key=" + secretKey, "--system",
	}
}

// operatorArgs returns args as the operator's executor receives them.
func operatorArgs(c *Context, args []string) []string {
	_, finalized := client.FinalizeCephCommandArgs("radosgw-admin", c.clusterInfo, slices.Clone(args), c.Context.ConfigDir)
	return finalized
}

// withKeyFiles returns args with its inline keys, which are the values of want, replaced by the
// key file arguments in got.
func withKeyFiles(args []string, want map[string]string, got []string) []string {
	files := keyFileArgs(got)
	var replaced []string
	for _, arg := range args {
		switch arg {
		case "--access-key", "--secret":
			continue
		case want[accessKeyFileFlag], "--access-key=" + want[accessKeyFileFlag]:
			replaced = append(replaced, accessKeyFileFlag+"="+files[accessKeyFileFlag])
		case want[secretKeyFileFlag], "--secret-key=" + want[secretKeyFileFlag]:
			replaced = append(replaced, secretKeyFileFlag+"="+files[secretKeyFileFlag])
		default:
			replaced = append(replaced, arg)
		}
	}
	return replaced
}

// assertKeysByFile asserts that args give exactly the keys in want by file and carry no key, and
// that radosgw-admin found each file holding exactly its key, in a directory and a file only their
// owner can reach.
func assertKeysByFile(t *testing.T, args []string, found map[string]keyFile, want map[string]string) {
	t.Helper()

	assert.NotContains(t, strings.Join(args, " "), fakeAccessKey)
	assert.NotContains(t, strings.Join(args, " "), fakeSecretKey)

	files := keyFileArgs(args)
	require.Equal(t, slices.Sorted(maps.Keys(want)), slices.Sorted(maps.Keys(files)), "keys given by file: %v", args)
	for flag, file := range files {
		got, ok := found[file]
		require.True(t, ok, "%s names %q, which was never looked at", flag, file)
		require.NoError(t, got.err)
		assert.Equal(t, want[flag], got.content, "%s", flag)
		assert.Equal(t, os.FileMode(0o600), got.mode, "%s", flag)
		assert.Equal(t, os.FileMode(0o700), got.dirMode, "%s", flag)
	}
}

var bothKeys = map[string]string{accessKeyFileFlag: fakeAccessKey, secretKeyFileFlag: fakeSecretKey}

func TestFitsKeyFile(t *testing.T) {
	for value, fits := range map[string]bool{
		fakeSecretKey:        true,
		"!~":                 true, // 0x21 and 0x7e, the ends of the range
		"":                   false,
		"FAKE KEY":           false,
		"FAKEKEY\n":          false,
		"FAKE\tKEY":          false,
		"FAKE\x01KEY":        false,
		"FAKE\x7fKEY":        false,
		"FAKE\xc3\xa9KEY":    false,
		"FAKE\xffKEY":        false,
		"FAKE\x00KEY":        false,
		"FAKEKEY\xc2\xa0":    false,
		"/+=-_.FAKEKEY0123*": true,
	} {
		assert.Equal(t, fits, fitsKeyFile(value), "%q", value)
	}
}

func TestCreateUserPassesKeysByFile(t *testing.T) {
	accessKey, secretKey := fakeAccessKey, fakeSecretKey
	for _, tc := range []struct {
		name    string
		user    ObjectUser
		want    map[string]string
		respond func(args []string) (string, error)
		wantErr bool
	}{
		{name: "both keys", user: dashboardUserWithKeys(), want: bothKeys, respond: respondToUserCommands},
		{name: "the command fails", user: dashboardUserWithKeys(), want: bothKeys, respond: failUserCreate, wantErr: true},
		{name: "the access key alone", user: dashboardUser(&accessKey, nil), want: map[string]string{accessKeyFileFlag: fakeAccessKey}, respond: respondToUserCommands},
		{name: "the secret key alone", user: dashboardUser(nil, &secretKey), want: map[string]string{secretKeyFileFlag: fakeSecretKey}, respond: respondToUserCommands},
	} {
		t.Run(tc.name, func(t *testing.T) {
			forgetKeyFileSupport(t)
			tmp := useTempDir(t)
			radosgwAdmin := &localRadosgwAdmin{usage: usageWithKeyFiles, respond: tc.respond}
			c := newKeyTestContext(t, radosgwAdmin.executor())

			_, _, err := CreateUser(c, tc.user, true)
			if tc.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}

			require.Len(t, radosgwAdmin.commands, 1)
			args := radosgwAdmin.commands[0]
			assertKeysByFile(t, args, radosgwAdmin.keyFiles, tc.want)
			assert.Equal(t, operatorArgs(c, withKeyFiles(userCreateArgs(tc.user), tc.want, args)), args)
			assertEmptyDir(t, tmp)
		})
	}
}

func TestCreateSystemUserPassesKeysByFile(t *testing.T) {
	forgetKeyFileSupport(t)
	tmp := useTempDir(t)
	radosgwAdmin := &localRadosgwAdmin{usage: usageWithKeyFiles, respond: respondToUserCommands}
	c := newKeyTestContext(t, radosgwAdmin.executor())

	err := createSystemUser(c, keyTestNamespace)
	assert.NoError(t, err)

	// `user info` first, which finds no user
	require.Len(t, radosgwAdmin.commands, 2)
	args := radosgwAdmin.commands[1]
	assertKeysByFile(t, args, radosgwAdmin.keyFiles, bothKeys)
	assert.Equal(t, operatorArgs(c, withKeyFiles(systemUserCreateArgs(fakeAccessKey, fakeSecretKey), bothKeys, args)), args)
	assertEmptyDir(t, tmp)
}

func TestAdminKeysInlineWhenFilesUnsupported(t *testing.T) {
	for _, tc := range []struct {
		name    string
		usage   string
		helpErr error
	}{
		{name: "radosgw-admin lacks the flags", usage: usageWithoutKeyFiles},
		{name: "the probe fails", helpErr: errors.New("exec: \"radosgw-admin\": executable file not found in $PATH")},
		{name: "the probe prints nothing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			forgetKeyFileSupport(t)
			tmp := useTempDir(t)
			radosgwAdmin := &localRadosgwAdmin{usage: tc.usage, helpErr: tc.helpErr, respond: respondToUserCommands}
			c := newKeyTestContext(t, radosgwAdmin.executor())

			_, _, err := CreateUser(c, dashboardUserWithKeys(), true)
			require.NoError(t, err)
			err = createSystemUser(c, keyTestNamespace)
			require.NoError(t, err)

			require.Len(t, radosgwAdmin.commands, 3)
			assert.Equal(t, operatorArgs(c, userCreateArgs(dashboardUserWithKeys())), radosgwAdmin.commands[0])
			assert.Equal(t, operatorArgs(c, systemUserCreateArgs(fakeAccessKey, fakeSecretKey)), radosgwAdmin.commands[2])
			assertEmptyDir(t, tmp)
		})
	}
}

// A key that is not printable ASCII without space sends every key of its command inline, exactly
// as before, with or without Multus.
func TestAdminKeysInlineWhenAKeyDoesNotFitAFile(t *testing.T) {
	const warning = "one of them is empty or holds a byte other than printable ASCII without space"
	for _, tc := range []struct {
		name                 string
		accessKey, secretKey string
	}{
		{name: "an empty key", accessKey: "", secretKey: fakeSecretKey},
		{name: "a trailing newline", accessKey: fakeAccessKey, secretKey: fakeSecretKey + "\n"},
		{name: "a space", accessKey: "FAKE ACCESSKEY", secretKey: fakeSecretKey},
		{name: "a control character", accessKey: fakeAccessKey, secretKey: "fake\x01SecretKey"},
		{name: "a byte outside ASCII", accessKey: "FAKE\xc3\xa9ACCESSKEY", secretKey: fakeSecretKey},
	} {
		t.Run(tc.name, func(t *testing.T) {
			user := dashboardUser(&tc.accessKey, &tc.secretKey)

			// the warning is given only where the keys would otherwise have left the command line
			for _, local := range []struct {
				usage    string
				warnings int
			}{
				{usage: usageWithKeyFiles, warnings: 2},
				{usage: usageWithoutKeyFiles, warnings: 0},
			} {
				t.Run("without Multus", func(t *testing.T) {
					forgetKeyFileSupport(t)
					tmp := useTempDir(t)
					logs := captureLogsAtLevel(t, capnslog.WARNING)
					radosgwAdmin := &localRadosgwAdmin{usage: local.usage, respond: respondToUserCommands}
					c := newKeyTestContext(t, radosgwAdmin.executor(), tc.accessKey, tc.secretKey)

					_, _, err := CreateUser(c, user, true)
					require.NoError(t, err)
					err = createSystemUser(c, keyTestNamespace)
					require.NoError(t, err)

					require.Len(t, radosgwAdmin.commands, 3)
					assert.Equal(t, operatorArgs(c, userCreateArgs(user)), radosgwAdmin.commands[0])
					assert.Equal(t, operatorArgs(c, systemUserCreateArgs(tc.accessKey, tc.secretKey)), radosgwAdmin.commands[2])
					assert.Equal(t, local.warnings, strings.Count(logs.String(), warning))
					assertEmptyDir(t, tmp)
				})
			}

			t.Run("under Multus", func(t *testing.T) {
				logs := captureLogsAtLevel(t, capnslog.WARNING)
				writes := countKeyFileWrites(t)
				proxy := newFakeCmdProxy(t, respondToUserCommands)
				c := newMultusKeyTestContext(t, tc.accessKey, tc.secretKey)

				_, _, err := CreateUser(c, user, true)
				require.NoError(t, err)
				err = createSystemUser(c, keyTestNamespace)
				require.NoError(t, err)

				assert.Empty(t, proxy.stdinCommands)
				require.Len(t, proxy.commands, 3)
				assert.Equal(t, append([]string{"radosgw-admin"}, userCreateArgs(user)...), proxy.commands[0])
				assert.Equal(t, append([]string{"radosgw-admin"}, systemUserCreateArgs(tc.accessKey, tc.secretKey)...), proxy.commands[2])
				assert.Equal(t, 0, *writes)
				assert.Equal(t, 2, strings.Count(logs.String(), warning))
			})
		})
	}
}

// The FIFO file I/O workaround runs `user create` again; every attempt gets key files of its own,
// which are gone before the next attempt.
func TestCreateUserRetriedWithKeyFiles(t *testing.T) {
	forgetKeyFileSupport(t)
	tmp := useTempDir(t)
	writes := countKeyFileWrites(t)
	attempts := 0
	var attemptFiles [][]string
	var leftBehind []string
	radosgwAdmin := &localRadosgwAdmin{usage: usageWithKeyFiles}
	radosgwAdmin.respond = func(args []string) (string, error) {
		attempts++
		for _, files := range attemptFiles {
			for _, file := range files {
				if _, err := os.Stat(file); !os.IsNotExist(err) {
					leftBehind = append(leftBehind, file)
				}
			}
		}
		attemptFiles = append(attemptFiles, slices.Collect(maps.Values(keyFileArgs(args))))
		if attempts == 1 {
			return "", errors.New("command terminated with exit code 5")
		}
		return dashboardAdminCreateJSON, nil
	}
	c := newKeyTestContext(t, radosgwAdmin.executor())

	_, _, err := CreateUser(c, dashboardUserWithKeys(), true)
	require.NoError(t, err)

	require.Len(t, radosgwAdmin.commands, 2)
	for i, retry := range [][]string{nil, {"--rgw-data-log-backing=omap"}} {
		args := radosgwAdmin.commands[i]
		assertKeysByFile(t, args, radosgwAdmin.keyFiles, bothKeys)
		want := append(withKeyFiles(userCreateArgs(dashboardUserWithKeys()), bothKeys, args), retry...)
		assert.Equal(t, operatorArgs(c, want), args)
	}
	assert.Equal(t, 4, *writes)
	assert.Empty(t, leftBehind)
	assertEmptyDir(t, tmp)
}

// Keys and the place for them in the arguments come together; anything else is an error, and no
// command runs.
func TestAdminKeysArgMisuse(t *testing.T) {
	keys := AdminKeys{keys: []adminKey{
		{inline: []string{"--access-key=" + fakeAccessKey}, fileFlag: accessKeyFileFlag, value: fakeAccessKey},
		{inline: []string{"--secret-key=" + fakeSecretKey}, fileFlag: secretKeyFileFlag, value: fakeSecretKey},
	}}
	for _, tc := range []struct {
		name string
		keys AdminKeys
		args []string
	}{
		{name: "keys without a place", keys: keys, args: []string{"realm", "pull"}},
		{name: "a place without keys", args: []string{"realm", "pull", AdminKeysArg}},
		{name: "two places", keys: keys, args: []string{"realm", "pull", AdminKeysArg, AdminKeysArg}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, usage := range []string{usageWithKeyFiles, usageWithoutKeyFiles} {
				t.Run("without Multus", func(t *testing.T) {
					forgetKeyFileSupport(t)
					tmp := useTempDir(t)
					radosgwAdmin := &localRadosgwAdmin{usage: usage, respond: respondToUserCommands}
					c := newKeyTestContext(t, radosgwAdmin.executor())

					_, err := RunAdminCommandWithKeys(c, false, tc.keys, tc.args...)
					assert.ErrorIs(t, err, errAdminKeys)
					assert.Empty(t, radosgwAdmin.commands)
					assertEmptyDir(t, tmp)
				})
			}

			t.Run("under Multus", func(t *testing.T) {
				proxy := newFakeCmdProxy(t, respondToUserCommands)
				c := newMultusKeyTestContext(t)

				_, err := RunAdminCommandWithKeys(c, false, tc.keys, tc.args...)
				assert.ErrorIs(t, err, errAdminKeys)
				assert.Empty(t, proxy.commands)
				assert.Empty(t, proxy.stdinCommands)
			})
		})
	}
}

func TestKeyFileProbeIsRemembered(t *testing.T) {
	useTempDir(t)

	t.Run("an answer", func(t *testing.T) {
		forgetKeyFileSupport(t)
		radosgwAdmin := &localRadosgwAdmin{usage: usageWithKeyFiles, respond: respondToUserCommands}
		c := newKeyTestContext(t, radosgwAdmin.executor())

		for range 3 {
			_, _, err := CreateUser(c, dashboardUserWithKeys(), true)
			require.NoError(t, err)
		}
		err := createSystemUser(c, keyTestNamespace)
		require.NoError(t, err)

		assert.Equal(t, 1, radosgwAdmin.probes)
	})

	t.Run("a failure, which is warned about once", func(t *testing.T) {
		forgetKeyFileSupport(t)
		logs := captureLogsAtLevel(t, capnslog.WARNING)
		radosgwAdmin := &localRadosgwAdmin{helpErr: errors.New("timed out"), respond: respondToUserCommands}
		c := newKeyTestContext(t, radosgwAdmin.executor())

		for range 3 {
			_, _, err := CreateUser(c, dashboardUserWithKeys(), true)
			require.NoError(t, err)
		}

		assert.Equal(t, 1, radosgwAdmin.probes)
		assert.Equal(t, 1, strings.Count(logs.String(), "it is unknown whether it reads them from files"))
		require.Len(t, radosgwAdmin.commands, 3)
		for _, args := range radosgwAdmin.commands {
			assert.Equal(t, operatorArgs(c, userCreateArgs(dashboardUserWithKeys())), args)
		}
	})
}

// In the integration tests every command runs in the toolbox, which cannot read the operator's
// files, so the keys stay inline there without a probe.
func TestAdminKeysInlineInTheToolbox(t *testing.T) {
	forgetKeyFileSupport(t)
	client.RunAllCephCommandsInToolboxPod = "rook-ceph-tools"
	t.Cleanup(func() { client.RunAllCephCommandsInToolboxPod = "" })
	var commands [][]string
	executor := &exectest.MockExecutor{
		MockExecuteCommandWithTimeout: func(_ time.Duration, command string, args ...string) (string, error) {
			commands = append(commands, append([]string{command}, args...))
			return dashboardAdminCreateJSON, nil
		},
	}
	c := newKeyTestContext(t, executor)

	_, _, err := CreateUser(c, dashboardUserWithKeys(), true)
	require.NoError(t, err)

	// no --help was run, and `user create` got its keys inline
	require.Len(t, commands, 1)
	command, want := client.FinalizeCephCommandArgs("radosgw-admin", c.clusterInfo, userCreateArgs(dashboardUserWithKeys()), c.Context.ConfigDir)
	assert.Equal(t, append([]string{command}, want...), commands[0])
}

func TestCreateUserWithoutKeysSkipsTheProbe(t *testing.T) {
	forgetKeyFileSupport(t)
	radosgwAdmin := &localRadosgwAdmin{usage: usageWithKeyFiles, respond: respondToUserCommands}
	c := newKeyTestContext(t, radosgwAdmin.executor())

	// the admin ops user is created without keys, which radosgw-admin generates
	_, _, err := CreateUser(c, ObjectUser{UserID: RGWAdminOpsUserSecretName, DisplayName: &rgwAdminOpsUserDisplayName}, false)
	require.NoError(t, err)

	assert.Equal(t, 0, radosgwAdmin.probes)
	require.Len(t, radosgwAdmin.commands, 1)
	assert.Equal(t, operatorArgs(c, []string{"user", "create", "--uid", RGWAdminOpsUserSecretName, "--display-name", rgwAdminOpsUserDisplayName}), radosgwAdmin.commands[0])
}

func TestAdminKeyFileWriteFailureIsAnError(t *testing.T) {
	t.Run("the directory", func(t *testing.T) {
		forgetKeyFileSupport(t)
		t.Setenv("TMPDIR", filepath.Join(t.TempDir(), "missing"))
		radosgwAdmin := &localRadosgwAdmin{usage: usageWithKeyFiles, respond: respondToUserCommands}
		c := newKeyTestContext(t, radosgwAdmin.executor())

		_, _, err := CreateUser(c, dashboardUserWithKeys(), true)
		assert.Error(t, err)
		err = createSystemUser(c, keyTestNamespace)
		assert.Error(t, err)

		// `user info` alone: neither command fell back to inline keys
		require.Len(t, radosgwAdmin.commands, 1)
		assert.Equal(t, "info", radosgwAdmin.commands[0][1])
	})

	t.Run("a file", func(t *testing.T) {
		forgetKeyFileSupport(t)
		tmp := useTempDir(t)
		previous := writeKeyFile
		writes := 0
		writeKeyFile = func(name string, data []byte, perm os.FileMode) error {
			writes++
			if writes == 2 {
				return errors.New("no space left on device")
			}
			return previous(name, data, perm)
		}
		t.Cleanup(func() { writeKeyFile = previous })
		radosgwAdmin := &localRadosgwAdmin{usage: usageWithKeyFiles, respond: respondToUserCommands}
		c := newKeyTestContext(t, radosgwAdmin.executor())

		_, _, err := CreateUser(c, dashboardUserWithKeys(), true)
		assert.Error(t, err)

		assert.Empty(t, radosgwAdmin.commands)
		// not retried as a FIFO file I/O error
		assert.Equal(t, 2, writes)
		// the first key's file is gone along with its directory
		assertEmptyDir(t, tmp)
	})
}

func TestAdminKeysOnStdinUnderMultus(t *testing.T) {
	accessKey, secretKey := fakeAccessKey, fakeSecretKey
	for _, tc := range []struct {
		name      string
		user      ObjectUser
		keyNames  []string
		userStdin string
		respond   func(args []string) (string, error)
		wantErr   bool
	}{
		{
			name: "both keys", user: dashboardUserWithKeys(), respond: respondToUserCommands,
			keyNames:  []string{"access-key", "access-key-file", "secret-key", "secret-key-file"},
			userStdin: fakeAccessKey + "\n" + fakeSecretKey + "\n",
		},
		{
			name: "the command fails", user: dashboardUserWithKeys(), respond: failUserCreate, wantErr: true,
			keyNames:  []string{"access-key", "access-key-file", "secret-key", "secret-key-file"},
			userStdin: fakeAccessKey + "\n" + fakeSecretKey + "\n",
		},
		{
			name: "the access key alone", user: dashboardUser(&accessKey, nil), respond: respondToUserCommands,
			keyNames:  []string{"access-key", "access-key-file"},
			userStdin: fakeAccessKey + "\n",
		},
		{
			name: "the secret key alone", user: dashboardUser(nil, &secretKey), respond: respondToUserCommands,
			keyNames:  []string{"secret-key", "secret-key-file"},
			userStdin: fakeSecretKey + "\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tmp := useTempDir(t)
			writes := countKeyFileWrites(t)
			proxy := newFakeCmdProxy(t, tc.respond)
			c := newMultusKeyTestContext(t)

			_, _, err := CreateUser(c, tc.user, true)
			if tc.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
			err = createSystemUser(c, keyTestNamespace)
			if tc.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}

			script := []string{"sh", "-c", rgwAdminKeysScript, "rgw-admin-keys"}
			// the user create commands, without their keys
			userArgs := slices.DeleteFunc(userCreateArgs(tc.user), func(arg string) bool {
				return arg == "--access-key" || arg == "--secret" || arg == fakeAccessKey || arg == fakeSecretKey
			})
			systemArgs := slices.Delete(systemUserCreateArgs(fakeAccessKey, fakeSecretKey), 7, 9)

			require.Len(t, proxy.stdinCommands, 2)
			assert.Equal(t, slices.Concat(script, tc.keyNames, []string{"--"}, userArgs), proxy.stdinCommands[0].command)
			assert.Equal(t, tc.userStdin, proxy.stdinCommands[0].stdin)
			assert.Equal(t, slices.Concat(script, []string{"access-key", "access-key-file", "secret-key", "secret-key-file", "--"}, systemArgs), proxy.stdinCommands[1].command)
			assert.Equal(t, fakeAccessKey+"\n"+fakeSecretKey+"\n", proxy.stdinCommands[1].stdin)
			for _, command := range proxy.stdinCommands {
				assert.NotContains(t, strings.Join(command.command, " "), fakeAccessKey)
				assert.NotContains(t, strings.Join(command.command, " "), fakeSecretKey)
			}

			// `user info` alone goes without stdin
			require.Len(t, proxy.commands, 1)
			assert.Equal(t, "info", proxy.commands[0][2])
			assert.Empty(t, proxy.unexpected)
			// nothing was written on the operator's side
			assert.Equal(t, 0, *writes)
			assertEmptyDir(t, tmp)
		})
	}
}

// keyScriptStub stands in for radosgw-admin in the cmd-proxy container. It answers --help with
// $STUB_USAGE. Otherwise it records its arguments NUL-separated, its umask, and the modes of each
// key file and of its directory along with a copy of the file. Then it either sends TERM to its
// process group, as timeout does, or writes to stdout and stderr and exits with $STUB_EXIT.
const keyScriptStub = `if [ "$1" = --help ]; then printf '%s\n' "$STUB_USAGE"; exit 0; fi
for a in "$@"; do printf '%s\0' "$a"; done >"$STUB_OUT/args"
umask >"$STUB_OUT/umask"
for a in "$@"; do
	case $a in --*-file=*)
		f=${a#*=}
		printf '%s %s\n' "$(stat -c %a "$f")" "$(stat -c %a "${f%/*}")" >"$STUB_OUT/${a%%=*}.mode"
		cp "$f" "$STUB_OUT/${a%%=*}"
	;; esac
done
if [ -n "$STUB_STOP" ]; then kill -TERM 0; fi
printf 'stub stdout\n'
printf 'stub stderr\n' >&2
exit "$STUB_EXIT"
`

// scriptRun is what one run of rgwAdminKeysScript left behind.
type scriptRun struct {
	exitCode       int
	stdout, stderr string
	// args are what the stub radosgw-admin was given, nil if it never ran with any
	args []string
	// keyFiles are the contents of the key files it was given, by flag, and keyModes their modes
	// and those of their directory
	keyFiles, keyModes map[string]string
	umask              string
	// scriptTmp is the TMPDIR the script ran with
	scriptTmp string
}

// runKeyScript runs command, which starts with "sh", under shell, with stdin, the stub
// radosgw-admin, and the directories in extraPath ahead of both on its PATH.
func runKeyScript(t *testing.T, shell string, command []string, stdin, usage string, env []string, extraPath ...string) scriptRun {
	t.Helper()
	stubOut, scriptTmp := t.TempDir(), t.TempDir()
	stubDir := writeStub(t, "radosgw-admin", keyScriptStub)
	path := strings.Join(append(extraPath, stubDir, os.Getenv("PATH")), string(os.PathListSeparator))

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	//nolint:gosec // the command under test, with the shell under test
	cmd := osexec.CommandContext(ctx, shell, command[1:]...)
	cmd.Env = append(os.Environ(), "PATH="+path, "TMPDIR="+scriptTmp, "STUB_USAGE="+usage, "STUB_OUT="+stubOut, "STUB_EXIT=0")
	cmd.Env = append(cmd.Env, env...)
	// a process group of its own, which the stub can stop without stopping the test
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Stdin = strings.NewReader(stdin)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr

	run := scriptRun{keyFiles: map[string]string{}, keyModes: map[string]string{}, scriptTmp: scriptTmp}
	if err := cmd.Run(); err != nil {
		var exitErr *osexec.ExitError
		require.ErrorAs(t, err, &exitErr)
		run.exitCode = exitErr.ExitCode()
	}
	require.NoError(t, ctx.Err(), "the script did not finish")
	run.stdout, run.stderr = stdout.String(), stderr.String()

	if recorded, err := os.ReadFile(filepath.Join(stubOut, "args")); err == nil {
		run.args = strings.Split(strings.TrimSuffix(string(recorded), "\x00"), "\x00")
	}
	if umask, err := os.ReadFile(filepath.Join(stubOut, "umask")); err == nil {
		run.umask = string(umask)
	}
	for _, flag := range []string{accessKeyFileFlag, secretKeyFileFlag} {
		if content, err := os.ReadFile(filepath.Join(stubOut, flag)); err == nil {
			run.keyFiles[flag] = string(content)
		}
		if modes, err := os.ReadFile(filepath.Join(stubOut, flag+".mode")); err == nil {
			run.keyModes[flag] = string(modes)
		}
	}
	return run
}

// writeStub writes an executable named name that runs script into a directory of its own.
func writeStub(t *testing.T, name, script string) string {
	dir := t.TempDir()
	//nolint:gosec // the stub has to be executable
	require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+script), 0o700))
	return dir
}

func testKeys(flags ...string) AdminKeys {
	var keys AdminKeys
	for _, flag := range flags {
		keys.keys = append(keys.keys, adminKey{fileFlag: flag, value: bothKeys[flag]})
	}
	return keys
}

// TestRgwAdminKeysScript runs the script, with the command and stdin cmdProxyCommand builds, under
// each of sh, bash and dash that the machine has, against a stub radosgw-admin.
func TestRgwAdminKeysScript(t *testing.T) {
	if err := osexec.Command("stat", "-c", "%a", ".").Run(); err != nil {
		t.Skipf("the stub radosgw-admin needs GNU stat: %v", err)
	}
	c := NewContext(&clusterd.Context{}, &client.ClusterInfo{Namespace: keyTestNamespace}, "my-store")
	args := []string{"user", "create", "--uid", "my-user", AdminKeysArg, "--yes-i-really-mean-it"}
	radosgwAdminArgs := []string{"user", "create", "--uid", "my-user", "--yes-i-really-mean-it"}

	for _, name := range []string{"sh", "bash", "dash"} {
		shell, err := osexec.LookPath(name)
		if err != nil {
			t.Logf("skipping %s, which is not installed", name)
			continue
		}
		t.Run(name, func(t *testing.T) {
			for _, tc := range []struct {
				name     string
				usage    string
				flags    []string
				exitCode int
				stopped  bool
				// wantKeyArgs are the arguments radosgw-admin is given for the keys, with each key
				// file written as its flag
				wantKeyArgs []string
			}{
				{
					name: "both keys by file", usage: usageWithKeyFiles, flags: []string{accessKeyFileFlag, secretKeyFileFlag},
					wantKeyArgs: []string{accessKeyFileFlag, secretKeyFileFlag},
				},
				{
					name: "both keys by file, radosgw-admin fails", usage: usageWithKeyFiles, flags: []string{accessKeyFileFlag, secretKeyFileFlag}, exitCode: 22,
					wantKeyArgs: []string{accessKeyFileFlag, secretKeyFileFlag},
				},
				{
					name: "both keys by file, timeout stops radosgw-admin", usage: usageWithKeyFiles, flags: []string{accessKeyFileFlag, secretKeyFileFlag}, exitCode: 143, stopped: true,
					wantKeyArgs: []string{accessKeyFileFlag, secretKeyFileFlag},
				},
				{
					name: "the access key alone by file", usage: usageWithKeyFiles, flags: []string{accessKeyFileFlag},
					wantKeyArgs: []string{accessKeyFileFlag},
				},
				{
					name: "the secret key alone by file", usage: usageWithKeyFiles, flags: []string{secretKeyFileFlag},
					wantKeyArgs: []string{secretKeyFileFlag},
				},
				{
					name: "both keys inline", usage: usageWithoutKeyFiles, flags: []string{accessKeyFileFlag, secretKeyFileFlag},
					wantKeyArgs: []string{"--access-key=" + fakeAccessKey, "--secret-key=" + fakeSecretKey},
				},
				{
					name: "both keys inline, radosgw-admin fails", usage: usageWithoutKeyFiles, flags: []string{accessKeyFileFlag, secretKeyFileFlag}, exitCode: 17,
					wantKeyArgs: []string{"--access-key=" + fakeAccessKey, "--secret-key=" + fakeSecretKey},
				},
				{
					name: "the access key alone inline", usage: usageWithoutKeyFiles, flags: []string{accessKeyFileFlag},
					wantKeyArgs: []string{"--access-key=" + fakeAccessKey},
				},
			} {
				t.Run(tc.name, func(t *testing.T) {
					command, stdin, err := testKeys(tc.flags...).cmdProxyCommand(c, args)
					require.NoError(t, err)
					assert.NotContains(t, strings.Join(command, " "), fakeAccessKey)
					assert.NotContains(t, strings.Join(command, " "), fakeSecretKey)

					env := []string{"STUB_EXIT=" + strconv.Itoa(tc.exitCode)}
					if tc.stopped {
						env = append(env, "STUB_STOP=1")
					}
					run := runKeyScript(t, shell, command, stdin, tc.usage, env)

					assert.Equal(t, tc.exitCode, run.exitCode)
					if !tc.stopped {
						assert.Equal(t, "stub stdout\n", run.stdout)
						assert.Equal(t, "stub stderr\n", run.stderr)
					}
					require.Len(t, run.args, len(radosgwAdminArgs)+len(tc.wantKeyArgs))
					assert.Equal(t, radosgwAdminArgs, run.args[:len(radosgwAdminArgs)])
					for i, wantKeyArg := range tc.wantKeyArgs {
						gotKeyArg := run.args[len(radosgwAdminArgs)+i]
						key, isFile := bothKeys[wantKeyArg]
						if !isFile {
							assert.Equal(t, wantKeyArg, gotKeyArg)
							continue
						}
						file, ok := strings.CutPrefix(gotKeyArg, wantKeyArg+"=")
						require.True(t, ok, gotKeyArg)
						assert.True(t, strings.HasPrefix(file, run.scriptTmp+string(filepath.Separator)), "%q is outside the script's TMPDIR", file)
						assert.Equal(t, key, run.keyFiles[wantKeyArg], wantKeyArg)
						assert.Equal(t, "600 700\n", run.keyModes[wantKeyArg], wantKeyArg)
					}
					// the key files are gone along with their directory
					assertEmptyDir(t, run.scriptTmp)
				})
			}

			t.Run("radosgw-admin runs with the umask the script was given", func(t *testing.T) {
				command, stdin, err := testKeys(accessKeyFileFlag, secretKeyFileFlag).cmdProxyCommand(c, args)
				require.NoError(t, err)
				run := runKeyScript(t, shell, command, stdin, usageWithKeyFiles, nil)

				//nolint:gosec // the shell under test
				umask, err := osexec.Command(shell, "-c", "umask").Output()
				require.NoError(t, err)
				assert.Equal(t, string(umask), run.umask)
			})

			t.Run("awkward radosgw-admin arguments", func(t *testing.T) {
				awkward := []string{"realm", "pull", "a b", "*", "-x", "k=v", "line one\nline two", ""}
				command, stdin, err := testKeys(accessKeyFileFlag, secretKeyFileFlag).cmdProxyCommand(c, append(slices.Clone(awkward), AdminKeysArg))
				require.NoError(t, err)
				run := runKeyScript(t, shell, command, stdin, usageWithKeyFiles, nil)

				assert.Equal(t, 0, run.exitCode)
				require.Len(t, run.args, len(awkward)+2)
				assert.Equal(t, awkward, run.args[:len(awkward)])
			})

			for _, tc := range []struct {
				name  string
				usage string
				stdin string
			}{
				{name: "stdin ends a key early, by file", usage: usageWithKeyFiles, stdin: fakeAccessKey + "\n"},
				{name: "stdin ends a key early, inline", usage: usageWithoutKeyFiles, stdin: fakeAccessKey + "\n"},
				{name: "stdin cuts a key short", usage: usageWithKeyFiles, stdin: fakeAccessKey + "\n" + fakeSecretKey[:5]},
				{name: "stdin holds an empty key", usage: usageWithKeyFiles, stdin: fakeAccessKey + "\n\n"},
			} {
				t.Run(tc.name, func(t *testing.T) {
					command, _, err := testKeys(accessKeyFileFlag, secretKeyFileFlag).cmdProxyCommand(c, args)
					require.NoError(t, err)
					run := runKeyScript(t, shell, command, tc.stdin, tc.usage, nil)

					assert.NotEqual(t, 0, run.exitCode)
					assert.Contains(t, run.stderr, "stdin holds fewer keys than named")
					assert.Nil(t, run.args, "radosgw-admin ran")
					assertEmptyDir(t, run.scriptTmp)
				})
			}

			for _, tc := range []struct {
				name     string
				keyNames []string
			}{
				{name: "no -- after the key names", keyNames: []string{"access-key", "access-key-file"}},
				{name: "an odd number of key names", keyNames: []string{"access-key", "--"}},
			} {
				t.Run(tc.name, func(t *testing.T) {
					command := slices.Concat([]string{"sh", "-c", rgwAdminKeysScript, "rgw-admin-keys"}, tc.keyNames, radosgwAdminArgs)
					run := runKeyScript(t, shell, command, fakeAccessKey+"\n", usageWithKeyFiles, nil)

					assert.NotEqual(t, 0, run.exitCode)
					assert.Contains(t, run.stderr, "no -- after the key names")
					assert.Nil(t, run.args, "radosgw-admin ran")
				})
			}

			for _, tc := range []struct {
				name   string
				mktemp string
			}{
				{name: "mktemp fails", mktemp: "exit 1\n"},
				{name: "a key file cannot be written", mktemp: "echo \"$STUB_OUT/missing\"\n"},
			} {
				t.Run(tc.name, func(t *testing.T) {
					command, stdin, err := testKeys(accessKeyFileFlag, secretKeyFileFlag).cmdProxyCommand(c, args)
					require.NoError(t, err)
					run := runKeyScript(t, shell, command, stdin, usageWithKeyFiles, nil, writeStub(t, "mktemp", tc.mktemp))

					assert.NotEqual(t, 0, run.exitCode)
					assert.Nil(t, run.args, "radosgw-admin ran")
				})
			}
		})
	}
}

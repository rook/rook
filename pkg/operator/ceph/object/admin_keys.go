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
	"context"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/pkg/errors"
	cephclient "github.com/rook/rook/pkg/daemon/ceph/client"
	"github.com/rook/rook/pkg/util/exec"
	"github.com/rook/rook/pkg/util/log"
)

// These flags make radosgw-admin read an S3 key from a file rather than from its argv, which other
// processes can read through /proc. They come from https://github.com/ceph/ceph/pull/71138, which
// no Ceph release carries yet, so whether a radosgw-admin accepts them is asked of that binary
// rather than inferred from a version.
const (
	accessKeyFileFlag = "--access-key-file"
	//nolint:gosec // a flag name, not a credential
	secretKeyFileFlag = "--secret-key-file"
)

// keyFileInlineFlags maps each key file flag to the flag that gives the same key inline.
var keyFileInlineFlags = map[string]string{
	accessKeyFileFlag: "--access-key",
	secretKeyFileFlag: "--secret-key",
}

// AdminKeysArg marks where the AdminKeys of a command go among its arguments. It holds a NUL byte,
// which no real argument can.
const AdminKeysArg = "\x00rgw-admin-keys"

// AdminKeys are the S3 keys given to one radosgw-admin command, by RunAdminCommandWithKeys.
type AdminKeys struct {
	keys []adminKey
}

// adminKey is one of the S3 keys given to a radosgw-admin command.
type adminKey struct {
	// inline gives the key on the command line, which every radosgw-admin accepts
	inline []string
	// fileFlag names a file holding the key instead
	fileFlag string
	value    string
}

// rgwAdminKeysScript runs radosgw-admin in the cmd-proxy container with S3 keys read from its
// stdin, so that the keys it is given are not carried in the pod exec request. It is a shell
// script because no Rook binary runs in that container. Keys that fitsKeyFile rejects never reach
// it: they stay on radosgw-admin's command line, and so in the exec request, as they always were.
//
// Its arguments are, for each line of stdin, the name of the flag that gives that key inline and
// the name of the flag that names a file holding it, then "--" and the arguments for radosgw-admin.
// The names come without their leading dashes so that the exec request does not read as passing a
// value to --secret-key. The keys go in files when radosgw-admin lists the file flags in its usage,
// and inline otherwise. A short stdin stops the script before radosgw-admin runs, since a missing
// key could make it create a user or zone with a key of its own. The signal traps let the EXIT
// trap remove the files when the script is stopped. The script exits with radosgw-admin's status.
const rgwAdminKeysScript = `keys=
while [ "$1" != -- ]; do
	[ $# -ge 3 ] || { echo "rgw-admin-keys: no -- after the key names" >&2; exit 2; }
	keys="$keys $1=$2"
	shift 2
done
shift
usage=$(radosgw-admin --help 2>&1 </dev/null)
files=true
for k in $keys; do
	case $usage in *"--${k#*=}"*) ;; *) files=false ;; esac
done
d=
trap '[ -z "$d" ] || rm -rf "$d"' EXIT
trap 'exit 129' HUP
trap 'exit 130' INT
trap 'exit 143' TERM
if $files; then
	d=$(mktemp -d) || exit
fi
for k in $keys; do
	IFS= read -r key && [ -n "$key" ] || { echo "rgw-admin-keys: stdin holds fewer keys than named" >&2; exit 1; }
	if $files; then
		(umask 077 && printf '%s' "$key" >"$d/${k#*=}") || exit
		set -- "$@" "--${k#*=}=$d/${k#*=}"
	else
		set -- "$@" "--${k%%=*}=$key"
	fi
done
radosgw-admin "$@" </dev/null
`

// cmdProxyExecutor is the part of exec.RemotePodCommandExecutor that runs radosgw-admin in the
// cmd-proxy container under Multus.
type cmdProxyExecutor interface {
	ExecCommandInContainerWithFullOutput(ctx context.Context, appLabel, containerName, namespace string, cmd ...string) (string, string, error)
	ExecCommandInContainerWithFullOutputWithTimeout(ctx context.Context, appLabel, containerName, namespace string, timeout time.Duration, cmd ...string) (string, string, error)
	ExecCommandInContainerWithStdinWithTimeout(ctx context.Context, appLabel, containerName, namespace string, timeout time.Duration, stdin io.Reader, cmd ...string) (string, string, error)
	CopyLocalFileToContainer(ctx context.Context, appLabel, containerName, namespace string, srcPath, dstPath string) error
}

// cmdProxyExecutorFor is a variable so that tests can stand in for the cmd-proxy container.
var cmdProxyExecutorFor = func(c *Context) cmdProxyExecutor {
	return &c.Context.RemoteExecutor
}

// errAdminKeys marks a failure to hand a command its keys. It comes before radosgw-admin runs, so
// it is not retried as a FIFO file I/O error.
var errAdminKeys = errors.New("failed to give radosgw-admin its S3 keys")

// writeKeyFile is a variable so that tests can make a write fail.
var writeKeyFile = os.WriteFile

// fitsKeyFile reports whether a key reaches radosgw-admin unchanged by file or through
// rgwAdminKeysScript. radosgw-admin rejects an empty key file and strips trailing whitespace from
// one, and the script reads one key per line; a key of printable ASCII other than space is safe
// from all of that.
func fitsKeyFile(value string) bool {
	if value == "" {
		return false
	}
	for _, b := range []byte(value) {
		if b < 0x21 || b > 0x7e {
			return false
		}
	}
	return true
}

// fitFiles reports whether the keys may leave the command line, which they do only all together.
func (k AdminKeys) fitFiles() bool {
	for _, key := range k.keys {
		if !fitsKeyFile(key.value) {
			return false
		}
	}
	return true
}

// warnInline says why keys that would otherwise have left the command line stay on it.
func warnInline(c *Context) {
	log.NamedWarning(c.NsName(), logger, "passing S3 keys to radosgw-admin on its command line, since one of them is empty or holds a byte other than printable ASCII without space")
}

func (k AdminKeys) inlineArgs() []string {
	var args []string
	for _, key := range k.keys {
		args = append(args, key.inline...)
	}
	return args
}

// spliceKeys returns args with keyArgs in place of AdminKeysArg, which args must hold exactly once.
func spliceKeys(args, keyArgs []string) ([]string, error) {
	i := slices.Index(args, AdminKeysArg)
	if i < 0 {
		return nil, errors.New("radosgw-admin arguments hold no place for their S3 keys")
	}
	if slices.Contains(args[i+1:], AdminKeysArg) {
		return nil, errors.New("radosgw-admin arguments hold more than one place for their S3 keys")
	}
	return slices.Concat(args[:i], keyArgs, args[i+1:]), nil
}

// noKeys returns an error if args holds a place for keys that the command was not given.
func noKeys(args []string) error {
	if slices.Contains(args, AdminKeysArg) {
		return errors.New("radosgw-admin arguments hold a place for S3 keys, but there are none")
	}
	return nil
}

// operatorArgs returns args with the keys in place for the operator's own radosgw-admin, along with
// a function that removes any key file they name. The caller calls it once the command has
// returned, whether or not the command succeeded.
func (k AdminKeys) operatorArgs(c *Context, args []string) ([]string, func(), error) {
	if len(k.keys) == 0 {
		if err := noKeys(args); err != nil {
			return nil, nil, err
		}
		return args, func() {}, nil
	}

	byFile := keyFilesSupported(c)
	if byFile && !k.fitFiles() {
		warnInline(c)
		byFile = false
	}
	if !byFile {
		args, err := spliceKeys(args, k.inlineArgs())
		return args, func() {}, err
	}

	fileArgs, removeKeyFiles, err := writeKeyFiles(c, k.keys)
	if err != nil {
		return nil, nil, err
	}
	args, err = spliceKeys(args, fileArgs)
	if err != nil {
		removeKeyFiles()
		return nil, nil, err
	}
	return args, removeKeyFiles, nil
}

// writeKeyFiles writes each key to a file of its own and returns the arguments that name the files,
// along with a function that removes them. It does not fall back to inline keys on failure, since
// radosgw-admin has said that it reads files.
func writeKeyFiles(c *Context, keys []adminKey) ([]string, func(), error) {
	// the directory is created with mode 0700, so only the operator's user can reach the files
	dir, err := os.MkdirTemp("", "rgw-admin-keys-")
	if err != nil {
		return nil, nil, errors.Wrap(err, "failed to create a directory for radosgw-admin key files")
	}
	removeKeyFiles := func() {
		if err := os.RemoveAll(dir); err != nil {
			log.NamedError(c.NsName(), logger, "failed to remove radosgw-admin key files in %q. %v", dir, err)
		}
	}

	args := make([]string, 0, len(keys))
	for _, key := range keys {
		file := filepath.Join(dir, strings.TrimPrefix(key.fileFlag, "--"))
		if err := writeKeyFile(file, []byte(key.value), 0o600); err != nil {
			removeKeyFiles()
			return nil, nil, errors.Wrapf(err, "failed to write radosgw-admin key file %q", file)
		}
		args = append(args, key.fileFlag+"="+file)
	}
	return args, removeKeyFiles, nil
}

// cmdProxyCommand returns the command that runs radosgw-admin with args and the keys in the
// cmd-proxy container, and what to stream to its stdin. Keys that may leave the command line go to
// rgwAdminKeysScript on its stdin; nothing is written on the operator's side.
func (k AdminKeys) cmdProxyCommand(c *Context, args []string) ([]string, string, error) {
	if len(k.keys) == 0 {
		if err := noKeys(args); err != nil {
			return nil, "", err
		}
		return append([]string{"radosgw-admin"}, args...), "", nil
	}

	if !k.fitFiles() {
		warnInline(c)
		args, err := spliceKeys(args, k.inlineArgs())
		if err != nil {
			return nil, "", err
		}
		return append([]string{"radosgw-admin"}, args...), "", nil
	}

	args, err := spliceKeys(args, nil)
	if err != nil {
		return nil, "", err
	}
	var keyNames []string
	var stdin strings.Builder
	for _, key := range k.keys {
		keyNames = append(keyNames, strings.TrimPrefix(keyFileInlineFlags[key.fileFlag], "--"), strings.TrimPrefix(key.fileFlag, "--"))
		stdin.WriteString(key.value + "\n")
	}
	command := slices.Concat([]string{"sh", "-c", rgwAdminKeysScript, "rgw-admin-keys"}, keyNames, []string{"--"}, args)
	return command, stdin.String(), nil
}

// keyFileSupport remembers whether the operator's radosgw-admin reads keys from files, which cannot
// change while the operator runs.
var keyFileSupport struct {
	sync.Mutex
	known     bool
	supported bool
}

// keyFilesSupported reports whether the operator's radosgw-admin reads keys from files, asking the
// binary the first time. A probe that fails is warned about and remembered as unsupported, which
// leaves the keys inline as they always were. The lock is held across the probe so that callers
// wait for its answer rather than probing again.
func keyFilesSupported(c *Context) bool {
	// the integration tests run every command in the toolbox, whose radosgw-admin was not probed
	// and cannot read the operator's files
	if cephclient.RunAllCephCommandsInToolboxPod != "" {
		return false
	}

	keyFileSupport.Lock()
	defer keyFileSupport.Unlock()

	if !keyFileSupport.known {
		supported, err := probeKeyFileSupport(c)
		if err != nil {
			log.NamedWarning(c.NsName(), logger, "passing S3 keys to radosgw-admin on its command line, since it is unknown whether it reads them from files. %v", err)
		} else {
			log.NamedDebug(c.NsName(), logger, "radosgw-admin reads S3 keys from files: %t", supported)
		}
		keyFileSupport.known, keyFileSupport.supported = true, supported
	}
	return keyFileSupport.supported
}

// probeKeyFileSupport asks the operator's radosgw-admin for its usage, which lists the file flags in
// a version that has them. radosgw-admin answers --help before it reads any configuration, so the
// probe needs no cluster arguments.
func probeKeyFileSupport(c *Context) (bool, error) {
	usage, err := c.Context.Executor.ExecuteCommandWithTimeout(exec.CephCommandsTimeout, "radosgw-admin", "--help")
	if err != nil {
		return false, errors.Wrap(err, "failed to run 'radosgw-admin --help'")
	}
	if strings.TrimSpace(usage) == "" {
		return false, errors.New("'radosgw-admin --help' printed nothing")
	}

	return strings.Contains(usage, accessKeyFileFlag) && strings.Contains(usage, secretKeyFileFlag), nil
}

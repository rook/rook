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

package exec

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/coreos/pkg/capnslog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

const stdinSecret = "EXAMPLESTDINSECRET0000000000000000000001"

// secretReader is a reader that fmt prints by value, secret included, as a reader a future caller
// passes might be.
type secretReader struct {
	secret string
}

func (secretReader) Read([]byte) (int, error) {
	return 0, io.EOF
}

// TestExecCommandInContainerWithStdinWithTimeout drives the exec far enough to issue the request.
// The stream cannot be established against a plain HTTP handler, which is why the error is
// ignored: what is under test is the argv the request carries, and what is logged.
func TestExecCommandInContainerWithStdinWithTimeout(t *testing.T) {
	stdin := secretReader{secret: stdinSecret}
	// the reader would be printed if the options were logged with it
	require.Contains(t, fmt.Sprintf("%+v", ExecOptions{Stdin: stdin}), stdinSecret)

	// buffered so the handler never blocks, and read only after the request has completed
	execQueries := make(chan url.Values, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/namespaces/rook-ceph/pods") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"kind":"PodList","apiVersion":"v1","metadata":{},"items":[{"metadata":{"name":"rook-ceph-mgr-a-0","namespace":"rook-ceph"}}]}`))
			return
		}
		if strings.HasSuffix(r.URL.Path, "/pods/rook-ceph-mgr-a-0/exec") {
			select {
			case execQueries <- r.URL.Query():
			default:
			}
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)

	config := &rest.Config{Host: server.URL}
	clientset, err := kubernetes.NewForConfig(config)
	require.NoError(t, err)

	logBuf := &bytes.Buffer{}
	capnslog.SetFormatter(capnslog.NewLogFormatter(logBuf, "", 0))
	capnslog.SetGlobalLogLevel(capnslog.DEBUG)
	t.Cleanup(func() {
		capnslog.SetFormatter(capnslog.NewDefaultFormatter(os.Stderr))
		capnslog.SetGlobalLogLevel(capnslog.INFO)
	})

	executor := &RemotePodCommandExecutor{ClientSet: clientset, RestClient: config}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)

	_, _, _ = executor.ExecCommandInContainerWithStdinWithTimeout(ctx, "rook-ceph-mgr", "cmd-proxy", "rook-ceph", 15*time.Second,
		stdin, "sh", "-c", "read -r key", "script")

	select {
	case query := <-execQueries:
		assert.Equal(t, []string{"timeout", "15", "sh", "-c", "read -r key", "script"}, query["command"])
		assert.Equal(t, []string{"true"}, query["stdin"])
		assert.NotContains(t, query.Encode(), stdinSecret)
	default:
		t.Error("the apiserver was never asked to exec anything")
	}
	assert.Contains(t, logBuf.String(), "ExecWithOptions")
	assert.NotContains(t, logBuf.String(), stdinSecret)
}

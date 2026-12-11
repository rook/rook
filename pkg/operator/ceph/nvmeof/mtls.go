/*
Copyright 2025 The Rook Authors. All rights reserved.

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

package nvmeof

import (
	"context"
	"fmt"
	"strings"

	"github.com/pkg/errors"
	cephv1 "github.com/rook/rook/pkg/apis/ceph.rook.io/v1"
	"github.com/rook/rook/pkg/operator/k8sutil"
	"gopkg.in/ini.v1"
	v1 "k8s.io/api/core/v1"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// With [gateway] enable_auth the gateway serves its gRPC API (port 5500) over mutual TLS only.
// It reads its own key and certificate from [mtls] server_key/server_cert and trusts exactly the
// certificate in [mtls] client_cert; the monitor client it starts connects back to it with
// client_key/client_cert and checks it against server_cert. Without enable_auth anyone who can
// reach the port can add hosts and namespaces, bypassing host authentication entirely.
//
// The certificates are not generated here: the clients of the API (Cinder, the nvmeof CLI) need
// the same client key and certificate, so whoever runs them provides the Secret.
const (
	mtlsVolName        = "nvmeof-mtls"
	mtlsHashAnnotation = "mtls-hash"
	mtlsMountDir       = "/tmp/nvmeof-mtls"
	// Where the init container copies the files and the generated nvmeof.conf points.
	mtlsDir = "/etc/ceph/mtls"
)

// The keys the Secret must have; each is also the file name under mtlsDir.
var mtlsFiles = []string{"server.key", "server.crt", "client.key", "client.crt"}

func mtlsSecretName(nvmeof *cephv1.CephNVMeOFGateway) string {
	return fmt.Sprintf("%s-%s-mtls", AppName, nvmeof.Name)
}

// mtlsEnabled reports whether [gateway] enable_auth is on in the configuration the gateways run
// with, read the way the gateway reads it (Python configparser getboolean). It may come from
// nvmeofConfig or from the ConfigMap that configMapRef names.
func mtlsEnabled(gatewayConfig *ini.File) bool {
	v := gatewayConfig.Section("gateway").Key("enable_auth").String()
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "yes", "true", "on":
		return true
	}
	return false
}

// checkMTLSSecret fails the reconcile while enable_auth is on and the Secret is missing or
// incomplete. Pods rolled out without it would not start, taking the gateways down one by one.
// It returns a hash of the certificates, which goes into the pod template so that replacing them
// rolls out the gateways: the init container copies them only when a pod starts.
func (r *ReconcileCephNVMeOFGateway) checkMTLSSecret(nvmeof *cephv1.CephNVMeOFGateway, enabled bool) (string, error) {
	if !enabled {
		return "", nil
	}
	name := mtlsSecretName(nvmeof)
	s, err := r.context.Clientset.CoreV1().Secrets(nvmeof.Namespace).Get(r.opManagerContext, name, metav1.GetOptions{})
	if kerrors.IsNotFound(err) {
		return "", errors.Errorf("gateway enable_auth is on but secret %q does not exist", name)
	} else if err != nil {
		return "", errors.Wrapf(err, "failed to get secret %q", name)
	}
	var b strings.Builder
	for _, k := range mtlsFiles {
		if len(s.Data[k]) == 0 {
			return "", errors.Errorf("secret %q has no %q", name, k)
		}
		fmt.Fprintf(&b, "%s:%x\n", k, s.Data[k])
	}
	return k8sutil.Hash(b.String()), nil
}

// mtlsSecretOwners maps a changed Secret to the CRs whose mTLS Secret it is, so that replacing the
// certificates is reconciled, and rolled out, without waiting for another change.
func mtlsSecretOwners(ctx context.Context, c client.Client, secret *v1.Secret) []reconcile.Request {
	if !strings.HasPrefix(secret.Name, AppName+"-") || !strings.HasSuffix(secret.Name, "-mtls") {
		return nil
	}
	gateways := &cephv1.CephNVMeOFGatewayList{}
	if err := c.List(ctx, gateways, client.InNamespace(secret.Namespace)); err != nil {
		logger.Errorf("failed to list nvmeof gateways after secret %q changed. %v", secret.Name, err)
		return nil
	}
	var requests []reconcile.Request
	for i := range gateways.Items {
		if mtlsSecretName(&gateways.Items[i]) == secret.Name {
			requests = append(requests, reconcile.Request{NamespacedName: types.NamespacedName{
				Namespace: gateways.Items[i].Namespace, Name: gateways.Items[i].Name,
			}})
		}
	}
	return requests
}

// mtlsVolumeAndMount mounts the Secret into the init container, which copies the files into
// mtlsDir like it does the keyring.
func mtlsVolumeAndMount(nvmeof *cephv1.CephNVMeOFGateway) (v1.Volume, v1.VolumeMount) {
	mode := int32(0o400)
	items := make([]v1.KeyToPath, 0, len(mtlsFiles))
	for _, f := range mtlsFiles {
		items = append(items, v1.KeyToPath{Key: f, Path: f, Mode: &mode})
	}
	v := v1.Volume{
		Name: mtlsVolName,
		VolumeSource: v1.VolumeSource{
			// #nosec G101 -- this is a Kubernetes Secret reference, not a credential value
			Secret: &v1.SecretVolumeSource{SecretName: mtlsSecretName(nvmeof), Items: items},
		},
	}
	m := v1.VolumeMount{Name: mtlsVolName, MountPath: mtlsMountDir, ReadOnly: true}
	return v, m
}

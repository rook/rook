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

package nvmeof

import (
	"github.com/pkg/errors"
	cephv1 "github.com/rook/rook/pkg/apis/ceph.rook.io/v1"
	"gopkg.in/ini.v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// effectiveGatewayConfig returns the nvmeof.conf the gateways run with: the one the operator
// generates from the CR, or the user's ConfigMap when configMapRef is set. Settings the operator
// acts on must be read from here, not from nvmeofConfig, which is ignored with configMapRef.
func (r *ReconcileCephNVMeOFGateway) effectiveGatewayConfig(nvmeof *cephv1.CephNVMeOFGateway) (*ini.File, error) {
	var content string
	if nvmeof.Spec.ConfigMapRef == "" {
		// The per-instance values (name, address) do not matter to the callers.
		var err error
		content, err = getNVMeOFGatewayConfig(nvmeofPoolName, "", "", nvmeof.Spec.Group, false, false, nvmeof.Spec.NVMeOFConfig)
		if err != nil {
			return nil, err
		}
	} else {
		name := nvmeof.Spec.ConfigMapRef
		cm, err := r.context.Clientset.CoreV1().ConfigMaps(nvmeof.Namespace).Get(r.opManagerContext, name, metav1.GetOptions{})
		if err != nil {
			return nil, errors.Wrapf(err, "failed to get configmap %q", name)
		}
		var ok bool
		if content, ok = cm.Data[configKey]; !ok {
			return nil, errors.Errorf("configmap %q has no %q", name, configKey)
		}
	}
	// Keys are case-insensitive, as in the gateway's configparser.
	cfg, err := ini.LoadSources(ini.LoadOptions{InsensitiveKeys: true}, []byte(content))
	if err != nil {
		return nil, errors.Wrap(err, "failed to parse nvmeof.conf")
	}
	return cfg, nil
}

// gatewayGroup is the group the gateways join. The gateway keeps its OMAP state per group, so
// everything tied to that state, like the encryption key, is per group too.
func gatewayGroup(cfg *ini.File) string {
	return cfg.Section("gateway").Key("group").String()
}

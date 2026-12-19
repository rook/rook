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

package migration

import (
	"context"

	"github.com/rook/rook/pkg/operator/k8sutil"
	"github.com/rook/rook/pkg/util/log"
	"k8s.io/client-go/kubernetes"
)

// DeploymentsRolledOut is false while no deployment matches labelSelector. The runner starts beside
// the controllers, so a deployment may still be fully rolled out on the previous Rook version's template.
func DeploymentsRolledOut(ctx context.Context, clientset kubernetes.Interface, namespace, labelSelector string) (bool, error) {
	deployments, err := k8sutil.GetDeployments(ctx, clientset, namespace, labelSelector)
	if err != nil {
		return false, err
	}
	if len(deployments.Items) == 0 {
		log.NamespacedDebug(namespace, logger, "no deployment with label %q yet", labelSelector)
		return false, nil
	}
	for i := range deployments.Items {
		d := &deployments.Items[i]
		if !k8sutil.DeploymentRolledOutByThisRook(d) {
			log.NamespacedDebug(namespace, logger, "deployment %q is not yet rolled out by this Rook version", d.Name)
			return false, nil
		}
	}
	return true, nil
}

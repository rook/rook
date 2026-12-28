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

// Package migration runs one-time migrations of existing clusters when the operator starts. See
// "One-time Upgrade Migrations" in Documentation/Contributing/development-flow.md.
package migration

import (
	"context"
	"time"

	"github.com/coreos/pkg/capnslog"
	cephv1 "github.com/rook/rook/pkg/apis/ceph.rook.io/v1"
	"github.com/rook/rook/pkg/clusterd"
	"github.com/rook/rook/pkg/operator/k8sutil"
	"github.com/rook/rook/pkg/util/log"
	rookversion "github.com/rook/rook/pkg/version"
	v1 "k8s.io/api/core/v1"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/version"
)

var logger = capnslog.NewPackageLogger("github.com/rook/rook", "op-migration")

// recordsConfigMapName holds the ID of each completed migration and the Rook version that completed it.
const recordsConfigMapName = "rook-ceph-migrations"

var retryInterval = 45 * time.Second

// Migration is a one-time change to a CephCluster. The runner calls Run until it reports done, so
// Run must be idempotent.
type Migration struct {
	ID  string
	Run func(ctx context.Context, c *clusterd.Context, cluster *cephv1.CephCluster) (done bool, err error)
}

// Runner is a manager.Runnable that runs the migrations until none is pending.
type Runner struct {
	context    *clusterd.Context
	namespace  string
	migrations []Migration
	version    string
}

func NewRunner(context *clusterd.Context, namespace string, migrations []Migration) *Runner {
	return &Runner{context: context, namespace: namespace, migrations: migrations, version: rookversion.Version}
}

func (r *Runner) Start(ctx context.Context) error {
	for r.runOnce(ctx) {
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(retryInterval):
		}
	}
	return nil
}

func (r *Runner) runOnce(ctx context.Context) (pending bool) {
	clusters, err := r.context.RookClientset.CephV1().CephClusters(r.namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		logger.Errorf("failed to list CephClusters. %v", err)
		return true
	}
	for i := range clusters.Items {
		if r.runCluster(ctx, &clusters.Items[i]) {
			pending = true
		}
	}
	return pending
}

func (r *Runner) runCluster(ctx context.Context, cluster *cephv1.CephCluster) (pending bool) {
	records, err := r.loadRecords(ctx, cluster)
	if err != nil {
		log.NamespacedError(cluster.Namespace, logger, "failed to load migration records. %v", err)
		return true
	}
	for _, m := range r.migrations {
		if _, done := records[m.ID]; done {
			continue
		}
		if !r.runMigration(ctx, cluster, m, records) {
			pending = true
		}
	}
	return pending
}

func (r *Runner) runMigration(ctx context.Context, cluster *cephv1.CephCluster, m Migration, records map[string]string) bool {
	nsName := types.NamespacedName{Namespace: cluster.Namespace, Name: cluster.Name}
	done, err := m.Run(ctx, r.context, cluster)
	if err != nil {
		log.NamedError(nsName, logger, "failed to run migration %q. %v", m.ID, err)
		return false
	}
	if !done {
		log.NamedDebug(nsName, logger, "migration %q is not done yet", m.ID)
		return false
	}
	records[m.ID] = r.version
	if err := r.saveRecords(ctx, cluster, records); err != nil {
		delete(records, m.ID)
		log.NamedError(nsName, logger, "failed to record migration %q. %v", m.ID, err)
		return false
	}
	log.NamedInfo(nsName, logger, "completed migration %q", m.ID)
	return true
}

// loadRecords drops records of a newer Rook version so that the migrations run again.
func (r *Runner) loadRecords(ctx context.Context, cluster *cephv1.CephCluster) (map[string]string, error) {
	cm, err := r.context.Clientset.CoreV1().ConfigMaps(cluster.Namespace).Get(ctx, recordsConfigMapName, metav1.GetOptions{})
	if kerrors.IsNotFound(err) {
		return map[string]string{}, nil
	}
	if err != nil {
		return nil, err
	}
	running, err := version.ParseSemantic(r.version)
	if err != nil {
		log.NamespacedWarning(cluster.Namespace, logger, "keeping migration records of newer Rook versions. %v", err)
	}
	records := map[string]string{}
	for key, completedBy := range cm.Data {
		if v, vErr := version.ParseSemantic(completedBy); running == nil || (vErr == nil && !v.GreaterThan(running)) {
			records[key] = completedBy
		}
	}
	if len(records) == len(cm.Data) {
		return records, nil
	}
	return records, r.saveRecords(ctx, cluster, records)
}

func (r *Runner) saveRecords(ctx context.Context, cluster *cephv1.CephCluster, records map[string]string) error {
	cm := &v1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: recordsConfigMapName, Namespace: cluster.Namespace}, Data: records}
	ref := &metav1.OwnerReference{APIVersion: cephv1.SchemeGroupVersion.String(), Kind: "CephCluster", Name: cluster.Name, UID: cluster.UID}
	if err := k8sutil.NewOwnerInfoWithOwnerRef(ref, cluster.Namespace).SetControllerReference(cm); err != nil {
		return err
	}
	_, err := k8sutil.CreateOrUpdateConfigMap(ctx, r.context.Clientset, cm)
	return err
}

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
	"encoding/json"
	"strings"

	"github.com/pkg/errors"
	cephv1 "github.com/rook/rook/pkg/apis/ceph.rook.io/v1"
	"github.com/rook/rook/pkg/clusterd"
	cephclient "github.com/rook/rook/pkg/daemon/ceph/client"
	cephconfig "github.com/rook/rook/pkg/operator/ceph/config"
	"github.com/rook/rook/pkg/operator/ceph/controller"
	"github.com/rook/rook/pkg/operator/ceph/migration"
	"github.com/rook/rook/pkg/util/exec"
	"github.com/rook/rook/pkg/util/log"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	utilerrors "k8s.io/apimachinery/pkg/util/errors"
)

// KeystonePasswordMigration removes the keystone admin password that earlier Rook versions left in
// the gateways' section of the mon config store, where RGW logs it on every start. Added in Rook
// v1.22.
var KeystonePasswordMigration = migration.Migration{
	ID:  "rgw-keystone-password-from-mon-store",
	Run: removeKeystonePasswordsFromMonStore,
}

type keystonePasswordMigration struct {
	ctx         context.Context
	context     *clusterd.Context
	cluster     *cephv1.CephCluster
	clusterInfo *cephclient.ClusterInfo
	unreachable bool
}

func removeKeystonePasswordsFromMonStore(ctx context.Context, c *clusterd.Context, cluster *cephv1.CephCluster) (bool, error) {
	stores, err := c.RookClientset.CephV1().CephObjectStores(cluster.Namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return false, errors.Wrap(err, "failed to list object stores")
	}
	m := &keystonePasswordMigration{ctx: ctx, context: c, cluster: cluster}
	allDone := true
	var errs []error
	for i := range stores.Items {
		store := &stores.Items[i]
		done, err := m.removePassword(store)
		if err != nil {
			errs = append(errs, errors.Wrapf(err, "failed to remove the keystone admin password of object store %q", store.Name))
		}
		allDone = allDone && done && err == nil
	}
	return allDone, utilerrors.NewAggregate(errs)
}

// removePassword waits until no gateway can still read the password from the mon config store: pods
// on an earlier pod template may lack Rook's password path flag. The spec and rollout are checked
// before the mon config store so that a store that needs no change costs no ceph command.
func (m *keystonePasswordMigration) removePassword(store *cephv1.CephObjectStore) (bool, error) {
	cfg, err := m.storeConfig(store)
	if err != nil || cfg == nil {
		return err == nil, err
	}
	// The deployment reflects the spec judged above only once the object store's reconcile applied it.
	if store.Status == nil || store.Status.ObservedGeneration != store.Generation {
		log.NamedDebug(controller.NsName(store.Namespace, store.Name), logger, "waiting for the object store's reconcile to apply its current spec")
		return false, nil
	}
	rolledOut, err := migration.DeploymentsRolledOut(m.ctx, m.context.Clientset, store.Namespace, cfg.storeLabelSelector())
	if err != nil || !rolledOut {
		return false, err
	}
	if cfg.clusterInfo, err = m.connect(); err != nil || cfg.clusterInfo == nil {
		return false, err
	}
	stored, err := keystoneSectionOptions(cfg)
	if err != nil {
		return false, err
	}
	if strings.TrimSpace(stored[keystonePasswordOption]) == "" {
		return true, nil
	}
	who := keystonePasswordSection(store)
	// The reconcile ignores a failure to store the gateway's options, so the path may not be there.
	if cfg.readsKeystonePasswordPathFromMonStore() && stored[keystonePasswordPathOption] == "" {
		log.NamedDebug(controller.NsName(store.Namespace, store.Name), logger, "waiting for %q to hold the %q that the object store sets", who, keystonePasswordPathOption)
		return false, nil
	}
	if err := cephconfig.GetMonStore(m.context, cfg.clusterInfo).Delete(who, keystonePasswordOption); err != nil {
		return false, errors.Wrapf(err, "failed to remove %q for %q from the mon configuration database", keystonePasswordOption, who)
	}
	return true, nil
}

// storeConfig returns nil when the store's spec alone shows there is nothing of Rook's to remove:
// Keystone is disabled, the gateways are external, Rook still stores the password, or the user's own
// password is stored under the same key.
func (m *keystonePasswordMigration) storeConfig(store *cephv1.CephObjectStore) (*clusterConfig, error) {
	cfg := &clusterConfig{context: m.context, store: store, clusterSpec: &m.cluster.Spec}
	if store.Spec.Auth.Keystone == nil || store.Spec.IsExternal() || cfg.userOwnsStoredPassword(keystonePasswordSection(store)) {
		return nil, nil
	}
	pathOptions, err := cfg.gatewayKeystonePasswordPathOptions(m.ctx)
	if err != nil {
		return nil, err
	}
	if cfg.storesKeystonePassword(&rgwConfig{Auth: store.Spec.Auth}, pathOptions) {
		return nil, nil
	}
	return cfg, nil
}

// connect returns nil while the cluster cannot be reached, checking once per run.
func (m *keystonePasswordMigration) connect() (*cephclient.ClusterInfo, error) {
	if m.clusterInfo != nil || m.unreachable {
		return m.clusterInfo, nil
	}
	clusterInfo, _, _, err := controller.LoadClusterInfo(m.context, m.ctx, m.cluster.Namespace, &m.cluster.Spec)
	if err != nil {
		return nil, errors.Wrap(err, "failed to load cluster info")
	}
	// The runner starts beside the cluster controller, which may not have written the connection
	// config yet, so wait instead of reporting an error.
	if _, err := cephclient.NewCephCommand(m.context, clusterInfo, []string{"status"}).RunWithTimeout(exec.CephCommandsTimeout); err != nil {
		log.NamespacedInfo(m.cluster.Namespace, logger, "waiting for the ceph cluster to be reachable. %v", err)
		m.unreachable = true
		return nil, nil
	}
	m.clusterInfo = clusterInfo
	return clusterInfo, nil
}

func keystoneSectionOptions(cfg *clusterConfig) (map[string]string, error) {
	stored, err := cfg.ownSectionOptions(keystonePasswordSection(cfg.store))
	return stored, errors.Wrapf(err, "failed to check for %q in the mon configuration database", keystonePasswordOption)
}

// keystonePasswordSection is the entity of the store's only RGW deployment, whose section held the password.
func keystonePasswordSection(store *cephv1.CephObjectStore) string {
	return generateCephXUser(instanceName(store.Name) + "-a")
}

func (c *clusterConfig) gatewayKeystonePasswordPathOptions(ctx context.Context) (map[string]string, error) {
	options := map[string]string{}
	for key, value := range c.store.Spec.Gateway.RgwConfig {
		if assimilatedKey(key) == keystonePasswordPathOption {
			options[key] = value
		}
	}
	for key, ref := range c.store.Spec.Gateway.RgwConfigFromSecret {
		if assimilatedKey(key) != keystonePasswordPathOption {
			continue
		}
		secret, err := c.context.Clientset.CoreV1().Secrets(c.store.Namespace).Get(ctx, ref.Name, metav1.GetOptions{})
		if err != nil {
			return nil, errors.Wrapf(err, "failed to get secret %q of rgwConfigFromSecret %q", ref.Name, key)
		}
		value, ok := secret.Data[ref.Key]
		if !ok {
			return nil, errors.Errorf("key %q of rgwConfigFromSecret %q not found in secret %q", ref.Key, key, ref.Name)
		}
		options[key] = string(value)
	}
	return options, nil
}

// A command flag is part of the pod template, so it reaches the gateways with the rollout.
func (c *clusterConfig) readsKeystonePasswordPathFromMonStore() bool {
	return c.gatewaySetsMonConfigOption(keystonePasswordPathOption) &&
		!c.gatewaySetsCommandFlag(keystonePasswordPathOption) &&
		!c.gatewaySetsCommandFlag(keystonePasswordOption)
}

// userOwnsStoredPassword reports whether removing Rook's copy of the password for who would remove
// the user's. The CephCluster's cephConfig and cephConfigFromSecret count too, since the cluster's
// reconcile would store the password there again.
func (c *clusterConfig) userOwnsStoredPassword(who string) bool {
	if c.gatewaySetsMonConfigOption(keystonePasswordOption) {
		return true
	}
	for key := range c.clusterSpec.CephConfig[who] {
		if assimilatedKey(key) == keystonePasswordOption {
			return true
		}
	}
	for key := range c.clusterSpec.CephConfigFromSecret[who] {
		if assimilatedKey(key) == keystonePasswordOption {
			return true
		}
	}
	return false
}

// ownSectionOptions returns the unmasked options stored in who's own section. It uses "config dump"
// because "config get" returns values inherited from less specific sections and can print options
// of other sections and masks.
func (c *clusterConfig) ownSectionOptions(who string) (map[string]string, error) {
	out, err := cephclient.NewCephCommand(c.context, c.clusterInfo, []string{"config", "dump"}).RunWithTimeout(exec.CephCommandsTimeout)
	if err != nil {
		// The output holds the cluster's configuration, so the errors do not include it.
		return nil, errors.Wrap(err, "failed to dump the mon configuration database")
	}
	type storedOption struct {
		Section string `json:"section"`
		Name    string `json:"name"`
		Value   string `json:"value"`
		Mask    string `json:"mask"`
	}
	var stored []storedOption
	if json.Unmarshal(out, &stored) != nil {
		return nil, errors.New("failed to parse the dump of the mon configuration database")
	}
	options := map[string]string{}
	for _, o := range stored {
		if o.Section == who && o.Mask == "" {
			options[o.Name] = o.Value
		}
	}
	return options, nil
}

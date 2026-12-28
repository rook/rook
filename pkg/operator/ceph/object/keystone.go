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
	"encoding/json"
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"

	"github.com/pkg/errors"
	cephclient "github.com/rook/rook/pkg/daemon/ceph/client"
	cephconfig "github.com/rook/rook/pkg/operator/ceph/config"
	"github.com/rook/rook/pkg/operator/ceph/controller"
	"github.com/rook/rook/pkg/operator/k8sutil"
	"github.com/rook/rook/pkg/util/exec"
	"github.com/rook/rook/pkg/util/log"
	appsv1 "k8s.io/api/apps/v1"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
)

// RGW reads the keystone admin password from the file named by rgw_keystone_admin_password_path
// rather than from rgw_keystone_admin_password in the mon config store, because RGW logs every
// value it receives from the mon config store and a crash writes that log out. The file is
// mounted from a Secret that Rook owns and writes only after validating the password, so RGW
// never reads a value Rook has not checked.
//
// Rook passes the path as a command line flag of the pod template that mounts the file, so a pod
// gets the path only if it mounts the file. RGW applies the mon config store to running pods, so a
// path stored there would reach pods started before the mount, which RGW would then fail to read.

//nolint:gosec // G101: where the keystone admin password is found and mounted, not the password
const (
	keystonePasswordVolumeName = "rgw-keystone-password"
	keystonePasswordDir        = "/etc/ceph/keystone"
	// keystonePasswordKey is both the key in the Rook-owned Secret and the name of the mounted file.
	keystonePasswordKey            = "password"
	keystoneServiceUserPasswordKey = "OS_PASSWORD"
	keystonePasswordOption         = "rgw_keystone_admin_password"
	keystonePasswordPathOption     = "rgw_keystone_admin_password_path"
)

// passesKeystonePasswordPath reports whether the gateways of a keystone-enabled store get the path
// of the password file on their command line. A command line flag outranks the mon config store,
// and RGW reads a non-empty path in preference to any password, so Rook leaves its flag out when
// gateway.rgwConfig or gateway.rgwConfigFromSecret set the password or the path, whatever its
// value, or gateway.rgwCommandFlags set the password. A path in gateway.rgwCommandFlags needs no
// exception: those flags come after Rook's, and RGW keeps the last.
func (c *clusterConfig) passesKeystonePasswordPath(rgwConfig *rgwConfig) bool {
	return rgwConfig.Auth.Keystone != nil &&
		!c.gatewaySetsKeystonePassword() &&
		!c.gatewaySetsMonConfigOption(keystonePasswordPathOption)
}

// setKeystonePasswordOption adds OS_PASSWORD to configOptions, the options Rook stores in the
// gateways' section of the mon config store, if storesKeystonePassword holds.
func (c *clusterConfig) setKeystonePasswordOption(rgwConfig *rgwConfig, configOptions map[string]string) {
	if c.storesKeystonePassword(rgwConfig, configOptions) {
		configOptions[keystonePasswordOption] = string(rgwConfig.KeystoneSecret.Data[keystoneServiceUserPasswordKey])
	}
}

// storesKeystonePassword reports whether Rook stores OS_PASSWORD in the mon config store for the
// gateways of a keystone-enabled store, as it did before it passed them the path of the password
// file. It does only when the store's gateway settings give RGW an empty password path, which
// either keeps Rook's flag out or outranks it, and with which RGW reads the password instead. It
// never does when those settings give RGW a password of their own. configOptions holds the store's
// own settings.
func (c *clusterConfig) storesKeystonePassword(rgwConfig *rgwConfig, configOptions map[string]string) bool {
	if rgwConfig.Auth.Keystone == nil || c.gatewaySetsKeystonePassword() {
		return false
	}
	userPath, set := c.gatewayKeystonePasswordPath(configOptions)
	return set && userPath == ""
}

// gatewayKeystonePasswordPath returns the rgw_keystone_admin_password_path that the store's gateway
// settings give RGW, and whether they give one. A flag in gateway.rgwCommandFlags outranks the mon
// config store. Otherwise configOptions holds the values of gateway.rgwConfig and
// gateway.rgwConfigFromSecret as Rook stores them, which assimilate-conf trims. A value that is
// empty under one spelling of the option counts as empty, since the spellings reach the mon config
// store in no fixed order.
func (c *clusterConfig) gatewayKeystonePasswordPath(configOptions map[string]string) (value string, set bool) {
	if value, set = c.gatewayKeystonePasswordFlag(); set {
		return value, true
	}
	for key, option := range configOptions {
		if assimilatedKey(key) != keystonePasswordPathOption {
			continue
		}
		option = strings.TrimSpace(option)
		if !set || option == "" {
			value, set = option, true
		}
	}
	return value, set
}

// gatewayKeystonePasswordFlag returns the rgw_keystone_admin_password_path that gateway.rgwCommandFlags
// give RGW, and whether they give one. RGW keeps the last of the flags of one name, which Rook passes
// in the order of their keys.
func (c *clusterConfig) gatewayKeystonePasswordFlag() (value string, set bool) {
	flags := c.store.Spec.Gateway.RgwCommandFlags
	want := cephconfig.NewFlag(keystonePasswordPathOption, "")
	for _, flag := range slices.Sorted(maps.Keys(flags)) {
		if cephconfig.NewFlag(flag, "") == want {
			value, set = flags[flag], true
		}
	}
	return value, set
}

// rolloutComplete reports whether every pod of the deployment runs its current pod template.
// updateDeploymentAndWait returns once any pod has a new template, so older pods may remain.
func rolloutComplete(d *appsv1.Deployment) bool {
	return d.Status.ObservedGeneration >= d.Generation &&
		d.Status.UpdatedReplicas == d.Status.Replicas &&
		d.Status.UpdatedReplicas >= ptr.Deref(d.Spec.Replicas, 1)
}

// userOwnsStoredPassword reports whether a keystone admin password the user sets is stored in the
// mon config store under the key where Rook stored the password for the RGW entity who, so that
// removing Rook's copy would remove the user's. Rook stores gateway.rgwConfig and
// gateway.rgwConfigFromSecret there on every reconcile. The CephCluster's cephConfig and
// cephConfigFromSecret for exactly that section are counted too, since the cluster's reconcile
// would store the password there again.
func (c *clusterConfig) userOwnsStoredPassword(who string) bool {
	if c.gatewaySetsMonConfigOption(keystonePasswordOption) {
		return true
	}
	if c.clusterSpec == nil {
		return false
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

func (c *clusterConfig) keystonePasswordSecretName() string {
	return fmt.Sprintf("%s-keystone-password", instanceName(c.store.Name))
}

// validateKeystonePassword returns an error unless the keystone Secret holds an OS_PASSWORD that
// RGW can read from the password file. It runs before anything else changes, while
// mapKeystoneSecretToConfig checks the Secret's other keys only when the mon config store is
// written. The error never includes the password.
func validateKeystonePassword(secret *v1.Secret) error {
	if secret == nil {
		return errors.New("cannot find keystone secret")
	}
	password := string(secret.Data[keystoneServiceUserPasswordKey])
	if password == "" {
		return errors.Errorf("missing or empty %s in keystone secret %q", keystoneServiceUserPasswordKey, secret.Name)
	}
	// RGW trims the file and then reads the last character of what is left without checking that
	// any is, so it aborts on a password of only whitespace (https://tracker.ceph.com/issues/83948).
	// This check can go once every Ceph release Rook supports has the fix.
	if strings.TrimSpace(password) == "" {
		return errors.Errorf("%s in keystone secret %q is only whitespace", keystoneServiceUserPasswordKey, secret.Name)
	}
	return nil
}

// reconcileKeystonePasswordSecret copies OS_PASSWORD from the user's keystone Secret into the
// Secret that the RGW pods mount. A password that fails validation fails the reconcile and leaves
// the Rook-owned Secret as it was, so running RGW pods keep the last good password. RGW reads the
// file again for every admin token request, so a new password reaches it once the kubelet updates
// the mounted file, without a restart.
func (c *clusterConfig) reconcileKeystonePasswordSecret(rgwConfig *rgwConfig) error {
	if rgwConfig.Auth.Keystone == nil {
		return nil
	}
	if err := validateKeystonePassword(rgwConfig.KeystoneSecret); err != nil {
		return err
	}
	secret := &v1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: c.keystonePasswordSecretName(), Namespace: c.store.Namespace},
		Data:       map[string][]byte{keystonePasswordKey: rgwConfig.KeystoneSecret.Data[keystoneServiceUserPasswordKey]},
		Type:       k8sutil.RookType,
	}
	if err := c.ownerInfo.SetControllerReference(secret); err != nil {
		return errors.Wrapf(err, "failed to set owner reference on secret %q", secret.Name)
	}
	if _, err := k8sutil.CreateOrUpdateSecret(c.clusterInfo.Context, c.context.Clientset, secret); err != nil {
		return errors.Wrapf(err, "failed to write the keystone admin password to secret %q", secret.Name)
	}
	return nil
}

// keystonePasswordVolumeAndMount returns the volume that projects the keystone admin password from
// the Rook-owned Secret, and its read-only mount in the RGW container. The key is projected with
// items rather than mounted with subPath, so that the kubelet updates the file when the Secret
// changes.
func (c *clusterConfig) keystonePasswordVolumeAndMount() (v1.Volume, v1.VolumeMount) {
	vol := v1.Volume{
		Name: keystonePasswordVolumeName,
		VolumeSource: v1.VolumeSource{
			Secret: &v1.SecretVolumeSource{
				SecretName: c.keystonePasswordSecretName(),
				Items: []v1.KeyToPath{
					// RGW runs as the 'ceph' user, which does not own the projected file.
					{Key: keystonePasswordKey, Path: keystonePasswordKey, Mode: new(int32(0o444))},
				},
			},
		},
	}
	mount := v1.VolumeMount{Name: keystonePasswordVolumeName, MountPath: keystonePasswordDir, ReadOnly: true}
	return vol, mount
}

func keystonePasswordFilePath() string {
	return path.Join(keystonePasswordDir, keystonePasswordKey)
}

// removeKeystonePasswordFromMonStore removes the keystone admin password that Rook stored in the
// gateway's section of the mon config store, where MonStore.SetAll would otherwise leave it and RGW
// would keep logging it each time it starts. The caller removes it once Rook no longer stores it.
// A pod started from an earlier pod template, without Rook's password path flag or with an empty
// path flag, may still read it, so the removal is deferred until every pod of the deployment runs
// the current pod template, and deferred tells the caller to requeue. When the gateways get their
// password path from the mon config store rather than from a flag, the removal is also deferred
// until the gateway's section holds that path.
//
// The removal is skipped only when the user's own password is stored under the same key. A password
// the user sets anywhere else is kept under another key, where Rook's copy, which it no longer
// updates, would otherwise override it or keep being logged.
func (c *clusterConfig) removeKeystonePasswordFromMonStore(rgwConfig *rgwConfig) (deferred bool, err error) {
	nsName := controller.NsName(c.store.Namespace, c.store.Name)
	who := generateCephXUser(rgwConfig.ResourceName)
	if rgwConfig.Auth.Keystone == nil || c.userOwnsStoredPassword(who) {
		return false, nil
	}
	// Checked first so that a store with nothing left to remove is never requeued on account of it.
	stored, err := c.ownSectionOptions(who)
	if err != nil {
		return false, errors.Wrapf(err, "failed to check for %q in the mon configuration database", keystonePasswordOption)
	}
	if strings.TrimSpace(stored[keystonePasswordOption]) == "" {
		return false, nil
	}
	// The caller ignores a failure to write the gateway's options, so the path may not be there.
	if c.readsKeystonePasswordPathFromMonStore() && stored[keystonePasswordPathOption] == "" {
		log.NamedInfo(nsName, logger, "deferring removal of %q from the mon configuration database until %q holds the %q that the object store sets", keystonePasswordOption, who, keystonePasswordPathOption)
		return true, nil
	}
	d, err := c.context.Clientset.AppsV1().Deployments(c.store.Namespace).Get(c.clusterInfo.Context, rgwConfig.ResourceName, metav1.GetOptions{})
	if err != nil {
		return false, errors.Wrapf(err, "failed to get rgw deployment %q", rgwConfig.ResourceName)
	}
	if !rolloutComplete(d) {
		log.NamedInfo(nsName, logger, "deferring removal of %q from the mon configuration database until every pod of rgw deployment %q runs the current pod template", keystonePasswordOption, d.Name)
		return true, nil
	}
	if err := cephconfig.GetMonStore(c.context, c.clusterInfo).Delete(who, keystonePasswordOption); err != nil {
		return false, errors.Wrapf(err, "failed to remove %q for %q from the mon configuration database", keystonePasswordOption, who)
	}
	return false, nil
}

// readsKeystonePasswordPathFromMonStore reports whether the gateways get their keystone admin
// password path from the mon config store: when gateway.rgwConfig or gateway.rgwConfigFromSecret
// set it, which keeps Rook's flag out, and no flag of gateway.rgwCommandFlags sets the path or the
// password. A flag is part of the pod template, so it reaches the gateways with the rollout.
func (c *clusterConfig) readsKeystonePasswordPathFromMonStore() bool {
	return c.gatewaySetsMonConfigOption(keystonePasswordPathOption) &&
		!c.gatewaySetsCommandFlag(keystonePasswordPathOption) &&
		!c.gatewaySetsCommandFlag(keystonePasswordOption)
}

// ownSectionOptions returns the options that who's own section of the mon config store holds
// without a mask, by name. It reads the stored entries with "config dump": "config get <who>
// <option>" returns the value who receives, which a less specific section may provide, and "config
// get <who>" can print an option beside the section and mask of another one.
func (c *clusterConfig) ownSectionOptions(who string) (map[string]string, error) {
	out, err := cephclient.NewCephCommand(c.context, c.clusterInfo, []string{"config", "dump"}).RunWithTimeout(exec.CephCommandsTimeout)
	if err != nil {
		// The output holds the cluster's configuration, so neither error includes it.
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

// assimilatedKey returns the option name Ceph reads from key in a file given to assimilate-conf:
// the key trimmed, with each run of whitespace replaced by an underscore.
func assimilatedKey(key string) string {
	return strings.Join(strings.Fields(key), "_")
}

// gatewaySetsKeystonePassword reports whether the store's gateway settings give RGW a keystone
// admin password of their own.
func (c *clusterConfig) gatewaySetsKeystonePassword() bool {
	return c.gatewaySetsMonConfigOption(keystonePasswordOption) || c.gatewaySetsCommandFlag(keystonePasswordOption)
}

// gatewaySetsMonConfigOption reports whether gateway.rgwConfig or gateway.rgwConfigFromSecret sets
// the option.
func (c *clusterConfig) gatewaySetsMonConfigOption(option string) bool {
	for key := range c.store.Spec.Gateway.RgwConfig {
		if assimilatedKey(key) == option {
			return true
		}
	}
	for key := range c.store.Spec.Gateway.RgwConfigFromSecret {
		if assimilatedKey(key) == option {
			return true
		}
	}
	return false
}

// gatewaySetsCommandFlag reports whether gateway.rgwCommandFlags sets the option, comparing the
// flags as Rook passes them to RGW.
func (c *clusterConfig) gatewaySetsCommandFlag(option string) bool {
	want := cephconfig.NewFlag(option, "")
	for flag := range c.store.Spec.Gateway.RgwCommandFlags {
		if cephconfig.NewFlag(flag, "") == want {
			return true
		}
	}
	return false
}

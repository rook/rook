/*
Copyright 2016 The Rook Authors. All rights reserved.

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

// Package object for the Ceph object store.
package object

import (
	"fmt"
	"net/http"
	"os"
	"reflect"
	"strconv"
	"strings"
	"syscall"

	"github.com/banzaicloud/k8s-objectmatcher/patch"
	"github.com/pkg/errors"
	cephv1 "github.com/rook/rook/pkg/apis/ceph.rook.io/v1"
	"github.com/rook/rook/pkg/clusterd"
	cephclient "github.com/rook/rook/pkg/daemon/ceph/client"
	"github.com/rook/rook/pkg/operator/ceph/cluster/mon"
	"github.com/rook/rook/pkg/operator/ceph/config"
	"github.com/rook/rook/pkg/operator/ceph/config/keyring"
	"github.com/rook/rook/pkg/operator/ceph/controller"
	"github.com/rook/rook/pkg/operator/ceph/pool"
	"github.com/rook/rook/pkg/operator/k8sutil"
	"github.com/rook/rook/pkg/util/exec"
	"github.com/rook/rook/pkg/util/log"
	v1 "k8s.io/api/core/v1"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

type clusterConfig struct {
	context               *clusterd.Context
	clusterInfo           *cephclient.ClusterInfo
	store                 *cephv1.CephObjectStore
	rookVersion           string
	clusterSpec           *cephv1.ClusterSpec
	ownerInfo             *k8sutil.OwnerInfo
	DataPathMap           *config.DataPathMap
	client                client.Client
	shouldRotateCephxKeys bool
}

type rgwConfig struct {
	ResourceName string
	DaemonID     string
	Realm        string
	ZoneGroup    string
	Zone         string

	Auth           cephv1.AuthSpec
	KeystoneSecret *v1.Secret
	// KeystonePasswordFileMounted is whether no pod of the deployment can lack the mount of the
	// keystone password file, decided once per reconcile by startRGWPods.
	KeystonePasswordFileMounted bool
	Protocols                   cephv1.ProtocolSpec
}

var updateDeploymentAndWait = mon.UpdateCephDeploymentAndWait

var insecureSkipVerify = "insecureSkipVerify"

func (c *clusterConfig) createOrUpdateStore(realmName, zoneGroupName, zoneName string, keystoneSecret *v1.Secret) (reconcile.Result, error) {
	nsName := controller.NsName(c.store.Namespace, c.store.Name)
	log.NamedInfo(nsName, logger, "creating object store")

	result, err := c.startRGWPods(realmName, zoneGroupName, zoneName, keystoneSecret)
	if err != nil {
		return reconcile.Result{}, errors.Wrap(err, "failed to start rgw pods")
	}

	objContext, err := NewMultisiteContext(c.context, c.clusterInfo, c.store)
	if err != nil {
		log.NamedWarning(nsName, logger, "failed to get object context for rgw. %v", err)
		return result, nil
	}

	if c.clusterSpec.Dashboard.Enabled {
		if !c.store.Spec.IsRGWDashboardEnabled() {
			disableRGWDashboard(objContext)
		} else if err = enableRGWDashboard(objContext); err != nil {
			log.NamedWarning(nsName, logger, "failed to enable dashboard for rgw. %v", err)
		}
	}

	log.NamedInfo(nsName, logger, "created object store")
	return result, nil
}

// startRGWPods returns a result that requeues the reconcile when work remains for after the RGW
// pods have all been replaced.
func (c *clusterConfig) startRGWPods(realmName, zoneGroupName, zoneName string, keystoneSecret *v1.Secret) (reconcile.Result, error) {
	nsName := controller.NsName(c.store.Namespace, c.store.Name)

	// backward compatibility, triggered during updates
	if c.store.Spec.Gateway.Instances < 1 {
		// Set the minimum of at least one instance
		log.NamedWarning(nsName, logger, "spec.gateway.instances must be set to at least 1")
		c.store.Spec.Gateway.Instances = 1
	}

	rgwsToSkipReconcile, err := controller.GetDaemonsToSkipReconcile(c.clusterInfo.Context, c.context, c.clusterInfo.Namespace, config.RgwType, AppName)
	if err != nil {
		return reconcile.Result{}, errors.Wrap(err, "failed to check for RGWs to skip reconcile")
	}

	if rgwsToSkipReconcile.Has(c.store.Name) {
		log.NamedWarning(nsName, logger, "skipping reconcile of rgw deployment with label %q", cephv1.SkipReconcileLabelKey)
		return reconcile.Result{}, nil
	}

	// start a new deployment and scale up
	// We force a single deployment and later set the deployment replica to the "instances" value
	desiredRgwInstances := 1
	result := reconcile.Result{}
	for i := range desiredRgwInstances {
		var err error

		daemonLetterID := k8sutil.IndexToName(i)

		// Each rgw is id'ed by <store_name>-<letterID>
		daemonName := fmt.Sprintf("%s-%s", c.store.Name, daemonLetterID)
		// resource name is rook-ceph-rgw-<store_name>-<daemon_name>
		resourceName := fmt.Sprintf("%s-%s-%s", AppName, c.store.Name, daemonLetterID)

		rgwConfig := &rgwConfig{
			ResourceName:   resourceName,
			DaemonID:       daemonName,
			Realm:          realmName,
			ZoneGroup:      zoneGroupName,
			Zone:           zoneName,
			Auth:           c.store.Spec.Auth,
			Protocols:      c.store.Spec.Protocols,
			KeystoneSecret: keystoneSecret,
		}

		// Before anything else changes, so that a rejected password leaves the store as it was:
		// generateKeyring may rotate the gateway's cephx key, which a failed reconcile would leave
		// unused, to be rotated again on every retry. The deployment's pods mount this Secret.
		if err := c.reconcileKeystonePasswordSecret(rgwConfig); err != nil {
			return reconcile.Result{}, errors.Wrap(err, "failed to reconcile the keystone admin password")
		}
		if c.targetsKeystonePasswordFile(rgwConfig) {
			rgwConfig.KeystonePasswordFileMounted, err = c.keystonePasswordFileMounted(rgwConfig)
			if err != nil {
				return reconcile.Result{}, errors.Wrap(err, "failed to reconcile the keystone admin password")
			}
		}

		// We set the owner reference of the Secret to the Object controller instead of the replicaset
		// because we watch for that resource and reconcile if anything happens to it
		secretResourceVersion, err := c.generateKeyring(rgwConfig)
		if err != nil {
			return reconcile.Result{}, errors.Wrap(err, "failed to create rgw keyring")
		}

		// Set the rgw config flags
		// Previously we were checking if the deployment was present, if not we would set the config flags
		// Which means that we would only set the flag on newly created CephObjectStore CR
		// Unfortunately, on upgrade we would not set the flags which is not ideal for old clusters where we were not setting those flags
		// The KV supports setting those flags even if the RGW is running
		log.NamedInfo(nsName, logger, "setting rgw config flags")
		monConfigOptions, err := c.setFlagsMonConfigStore(rgwConfig)
		if err != nil {
			// Getting EPERM typically happens when the flag may not be modified at runtime
			// This is fine to ignore
			code, ok := exec.ExitStatus(err)
			if ok && code != int(syscall.EPERM) {
				return reconcile.Result{}, errors.Wrap(err, "failed to set default rgw config options")
			}
		}

		if c.awaitsKeystonePasswordMount(rgwConfig) {
			log.NamedInfo(nsName, logger, "keeping the keystone admin password in the mon configuration database until every pod of rgw deployment %q mounts the password file", resourceName)
			result = waitForRequeueIfObjectStoreNotReady
		}

		// Create deployment
		deployment, err := c.createDeployment(rgwConfig)
		if err != nil {
			return reconcile.Result{}, errors.Wrap(err, "failed to create rgw deployment")
		}
		log.NamedInfo(nsName, logger, "object store %q deployment %q created", c.store.Name, deployment.Name)

		// Set owner ref to cephObjectStore object
		err = c.ownerInfo.SetControllerReference(deployment)
		if err != nil {
			return reconcile.Result{}, errors.Wrapf(err, "failed to set owner reference for rgw deployment %q", deployment.Name)
		}

		// Set the deployment hash as an annotation
		err = patch.DefaultAnnotator.SetLastAppliedAnnotation(deployment)
		if err != nil {
			return reconcile.Result{}, errors.Wrapf(err, "failed to set annotation for deployment %q", deployment.Name)
		}

		// apply cephx secret resource version to pod to ensure it restarts when keyring updates
		deployment.Spec.Template.Annotations[keyring.CephxKeyIdentifierAnnotation] = secretResourceVersion

		_, createErr := c.context.Clientset.AppsV1().Deployments(c.store.Namespace).Create(c.clusterInfo.Context, deployment, metav1.CreateOptions{})
		if createErr != nil {
			if !kerrors.IsAlreadyExists(createErr) {
				return reconcile.Result{}, errors.Wrap(createErr, "failed to create rgw deployment")
			}
			log.NamedInfo(nsName, logger, "object store %q deployment %q already exists. updating if needed", c.store.Name, deployment.Name)
			if err := updateDeploymentAndWait(c.context, c.clusterInfo, deployment, config.RgwType, daemonLetterID, c.clusterSpec.SkipUpgradeChecks, c.clusterSpec.ContinueUpgradeAfterChecksEvenIfNotHealthy); err != nil {
				return reconcile.Result{}, errors.Wrapf(err, "failed to update object store %q deployment %q", c.store.Name, deployment.Name)
			}
		}

		// Rook removes the password once it no longer stores it, and only after the deployment step,
		// since pods started with earlier command line flags may read it. Whether it stores the
		// password is known only from options it generated.
		if _, storesPassword := monConfigOptions[keystonePasswordOption]; monConfigOptions != nil && !storesPassword {
			deferred, err := c.removeKeystonePasswordFromMonStore(rgwConfig, monConfigOptions)
			if err != nil {
				return reconcile.Result{}, err
			}
			if deferred {
				result = waitForRequeueIfObjectStoreNotReady
			}
		}

		// Generate the mime.types file after the rep. controller as well for the same reason as keyring
		if err := c.generateMimeTypes(); err != nil {
			return reconcile.Result{}, errors.Wrap(err, "failed to generate the rgw mime.types config")
		}
	}

	// scale down scenario
	deps, err := k8sutil.GetDeployments(c.clusterInfo.Context, c.context.Clientset, c.store.Namespace, c.storeLabelSelector())
	if err != nil {
		log.NamedWarning(nsName, logger, "could not get deployments for object store %q (matching label selector %q). %v", c.store.Name, c.storeLabelSelector(), err)
	}

	currentRgwInstances := int(len(deps.Items))
	if currentRgwInstances > desiredRgwInstances {
		log.NamedInfo(nsName, logger, "found more rgw deployments %d than desired %d in object store %q, scaling down", currentRgwInstances, c.store.Spec.Gateway.Instances, c.store.Name)
		diffCount := currentRgwInstances - desiredRgwInstances
		for i := 0; i < diffCount; {
			depIDToRemove := currentRgwInstances - 1
			depNameToRemove := fmt.Sprintf("%s-%s-%s", AppName, c.store.Name, k8sutil.IndexToName(depIDToRemove))
			if err := k8sutil.DeleteDeployment(c.clusterInfo.Context, c.context.Clientset, c.store.Namespace, depNameToRemove); err != nil {
				log.NamedWarning(nsName, logger, "error during deletion of deployment %q resource. %v", depNameToRemove, err)
			}
			currentRgwInstances = currentRgwInstances - 1
			i++

			// Delete the Secret key
			secretToRemove := c.generateSecretName(k8sutil.IndexToName(depIDToRemove))
			err = c.context.Clientset.CoreV1().Secrets(c.store.Namespace).Delete(c.clusterInfo.Context, secretToRemove, metav1.DeleteOptions{})
			if err != nil && !kerrors.IsNotFound(err) {
				log.NamedWarning(nsName, logger, "failed to delete rgw secret %q. %v", secretToRemove, err)
			}

			err := c.deleteRgwCephObjects(depNameToRemove)
			if err != nil {
				log.NamedWarning(nsName, logger, "%v", err)
			}
		}
		// verify scale down was successful
		deps, err = k8sutil.GetDeployments(c.clusterInfo.Context, c.context.Clientset, c.store.Namespace, c.storeLabelSelector())
		if err != nil {
			log.NamedWarning(nsName, logger, "could not get deployments for object store %q (matching label selector %q). %v", c.store.Name, c.storeLabelSelector(), err)
		}

		currentRgwInstances = len(deps.Items)
		if currentRgwInstances == desiredRgwInstances {
			log.NamedInfo(nsName, logger, "successfully scaled down rgw deployments to %d in object store %q", desiredRgwInstances, c.store.Name)
		}
	}

	return result, nil
}

// Delete the object store.
// WARNING: This is a very destructive action that deletes all metadata and data pools.
func (c *clusterConfig) deleteStore() {
	nsName := controller.NsName(c.store.Namespace, c.store.Name)
	log.NamedInfo(nsName, logger, "deleting object store")

	if !c.store.Spec.IsExternal() {
		// Stop the gateways first. Once their keys and pools are gone they can't run, and would keep
		// crashing until the deployments are garbage collected after the finalizer is removed.
		c.deleteRgwDeployments()

		// Delete rgw CephX keys and configuration in centralized mon database
		for i := 0; i < int(c.store.Spec.Gateway.Instances); i++ {
			daemonLetterID := k8sutil.IndexToName(i)
			depNameToRemove := fmt.Sprintf("%s-%s-%s", AppName, c.store.Name, daemonLetterID)

			err := c.deleteRgwCephObjects(depNameToRemove)
			if err != nil {
				log.NamedError(nsName, logger, "failed to delete rgw CephX keys and configuration. Error: %v", err)
			}
		}

		// Delete the realm and pools.
		// NewMultisiteContext may return nil objContext when the CephObjectStore references a
		// CephObjectZone (spec.zone.name is set) and the zone, zone group, or realm CR is already
		// gone. Each of them waits for the resources that reference it, so this happens only in
		// corner cases, such as a finalizer that was removed by hand.
		// Guard against nil to avoid a panic in that case — realm/pool cleanup is best-effort anyway.
		objContext, err := NewMultisiteContext(c.context, c.clusterInfo, c.store)
		if err != nil {
			log.NamedError(nsName, logger, "failed to set multisite on object store %q. Error: %v", c.store.Name, err)
		}

		if objContext != nil {
			objContext.Endpoint = c.store.Status.Info["endpoint"]

			disableRGWDashboard(objContext)

			err = deleteRealmAndPools(objContext, c.store.Spec)
			if err != nil {
				log.NamedError(nsName, logger, "failed to delete the realm and pools. Error: %v", err)
			}
		} else {
			log.NamedWarning(nsName, logger, "skipping realm/pool deletion: multisite context not available (zone/zonegroup/realm CRDs may already be deleted)")
		}
	}

	log.NamedInfo(nsName, logger, "done deleting object store")
}

// deleteRgwDeployments deletes the store's rgw deployments and waits for their pods to be gone.
func (c *clusterConfig) deleteRgwDeployments() {
	nsName := controller.NsName(c.store.Namespace, c.store.Name)
	deps, err := k8sutil.GetDeployments(c.clusterInfo.Context, c.context.Clientset, c.store.Namespace, c.storeLabelSelector())
	if err != nil {
		log.NamedWarning(nsName, logger, "failed to list rgw deployments to delete. %v", err)
		return
	}
	for _, d := range deps.Items {
		if err := k8sutil.DeleteDeployment(c.clusterInfo.Context, c.context.Clientset, c.store.Namespace, d.Name); err != nil {
			log.NamedWarning(nsName, logger, "failed to delete rgw deployment %q. %v", d.Name, err)
		}
	}
}

func (c *clusterConfig) deleteRgwCephObjects(depNameToRemove string) error {
	nsName := controller.NsName(c.store.Namespace, c.store.Name)
	log.NamedInfo(nsName, logger, "deleting rgw CephX key and configuration in centralized mon database for %q", depNameToRemove)

	// Delete configuration in centralized mon database
	err := c.deleteFlagsMonConfigStore(depNameToRemove)
	if err != nil {
		return err
	}

	err = cephclient.AuthDelete(c.context, c.clusterInfo, generateCephXUser(depNameToRemove))
	if err != nil {
		return err
	}

	log.NamedInfo(nsName, logger, "completed deleting rgw CephX key and configuration in centralized mon database for %q", depNameToRemove)
	return nil
}

func instanceName(name string) string {
	return fmt.Sprintf("%s-%s", AppName, name)
}

func (c *clusterConfig) storeLabelSelector() string {
	return fmt.Sprintf("rook_object_store=%s", c.store.Name)
}

// Validate the object store arguments
func (r *ReconcileCephObjectStore) validateStore(s *cephv1.CephObjectStore) error {
	if err := cephv1.ValidateObjectSpec(s); err != nil {
		return err
	}

	if err := s.Spec.Gateway.AdditionalVolumeMounts.ValidateSubPaths(); err != nil {
		return errors.Wrap(err, "invalid gateway.additionalVolumeMounts")
	}

	if err := validateMonConfigOptions(&s.Spec); err != nil {
		return err
	}

	// Scan all pools to check if cluster uses device classes
	usesDeviceClass, err := pool.ClusterUsesDeviceClasses(r.opManagerContext, r.client, r.clusterInfo)
	if err != nil {
		return errors.Wrap(err, "failed to scan device classes")
	}

	// Validate the pool settings, but allow for empty pools specs in case they have already been created
	// such as by the ceph mgr
	if !EmptyPool(s.Spec.MetadataPool) {
		if err := pool.ValidatePoolSpec(r.context, r.clusterInfo, r.clusterSpec, &s.Spec.MetadataPool, usesDeviceClass); err != nil {
			return errors.Wrap(err, "invalid metadata pool spec")
		}
	}
	if !EmptyPool(s.Spec.DataPool) {
		if err := pool.ValidatePoolSpec(r.context, r.clusterInfo, r.clusterSpec, &s.Spec.DataPool, usesDeviceClass); err != nil {
			return errors.Wrap(err, "invalid data pool spec")
		}
	}

	return nil
}

func (c *clusterConfig) generateSecretName(id string) string {
	return fmt.Sprintf("%s-%s-%s-keyring", AppName, c.store.Name, id)
}

func EmptyPool(pool cephv1.PoolSpec) bool {
	return reflect.DeepEqual(pool, cephv1.PoolSpec{})
}

func GetStableDomainName(s *cephv1.CephObjectStore) string {
	if !s.Spec.IsExternal() {
		return s.GetServiceDomainName()
	}
	return s.Spec.Gateway.ExternalRgwEndpoints[0].String()
}

func getAllDomainNames(s *cephv1.CephObjectStore) []string {
	nsName := controller.NsName(s.Namespace, s.Name)
	if s.Spec.IsExternal() {
		domains := []string{}
		for _, e := range s.Spec.Gateway.ExternalRgwEndpoints {
			domains = append(domains, e.String())
		}
		log.NamedDebug(nsName, logger, "domains: +%v", domains)
		return domains
	}

	// do not return hosting.dnsNames in this list because Rook has no way of knowing for sure how
	// they can be used. some might be TLS-only or non-TLS, or inaccessible from k8s
	return []string{s.GetServiceDomainName()}
}

func getAllDNSEndpoints(s *cephv1.CephObjectStore, port int32, secure bool) []string {
	endpoints := []string{}
	for _, d := range getAllDomainNames(s) {
		endpoints = append(endpoints, BuildDNSEndpoint(d, port, secure))
	}
	return endpoints
}

// ParseDomainName parses the name and namespace from the dns name
func ParseDomainName(domainName string) (types.NamespacedName, error) {
	parsedDomain := strings.Split(domainName, ".")
	if len(parsedDomain) != 3 ||
		parsedDomain[0] == "" ||
		parsedDomain[1] == "" ||
		parsedDomain[2] != svcDNSSuffix {
		return types.NamespacedName{}, errors.Errorf("malformed domain name %q", domainName)
	}
	name := strings.TrimPrefix(parsedDomain[0], AppName+"-")
	if name == parsedDomain[0] || name == "" {
		return types.NamespacedName{}, errors.Errorf("malformed subdomain name %q", parsedDomain[0])
	}
	return types.NamespacedName{Name: name, Namespace: parsedDomain[1]}, nil
}

// BuildDNSEndpoint builds the dns name to reach the service endpoint
func BuildDNSEndpoint(domainName string, port int32, secure bool) string {
	httpPrefix := "http"
	if secure {
		httpPrefix = "https"
	}
	return fmt.Sprintf("%s://%s:%d", httpPrefix, domainName, port)
}

// GetTlsCaCert fetches the CA cert for internal RGW requests
func GetTlsCaCert(objContext *Context, objectStoreSpec *cephv1.ObjectStoreSpec) ([]byte, bool, error) {
	var insecureTLS, ok bool
	ctx := objContext.clusterInfo.Context
	var (
		tlsCert []byte
		err     error
	)

	if objectStoreSpec.Gateway.SSLCertificateRef != "" {
		tlsSecretCert, err := objContext.Context.Clientset.CoreV1().Secrets(objContext.clusterInfo.Namespace).Get(ctx, objectStoreSpec.Gateway.SSLCertificateRef, metav1.GetOptions{})
		if err != nil {
			return nil, false, errors.Wrapf(err, "failed to get secret %q containing TLS certificate defined in %q", objectStoreSpec.Gateway.SSLCertificateRef, objContext.Name)
		}
		switch tlsSecretCert.Type {
		case v1.SecretTypeOpaque:
			tlsCert, ok = tlsSecretCert.Data[certKeyName]
			if !ok {
				return nil, false, errors.Errorf("failed to get TLS certificate from secret, token is %q but key %q does not exist", v1.SecretTypeOpaque, certKeyName)
			}
		case v1.SecretTypeTLS:
			tlsCert, ok = tlsSecretCert.Data[v1.TLSCertKey]
			if !ok {
				return nil, false, errors.Errorf("failed to get TLS certificate from secret, token is %q but key %q does not exist", v1.SecretTypeTLS, v1.TLSCertKey)
			}
		default:
			return nil, false, errors.Errorf("failed to get TLS certificate from secret, unknown secret type %q", tlsSecretCert.Type)
		}
		// If the secret contains an indication that the TLS connection should be insecure, then
		// let's apply it to the client.
		insecureTLSStr, ok := tlsSecretCert.Data[insecureSkipVerify]
		if ok {
			insecureTLS, err = strconv.ParseBool(string(insecureTLSStr))
			if err != nil {
				return nil, false, errors.Wrap(err, "failed to parse insecure tls bool option")
			}
		}
	} else if objectStoreSpec.GetServiceServingCert() != "" {
		tlsCert, err = os.ReadFile(ServiceServingCertCAFile)
		if err != nil {
			return nil, false, errors.Wrapf(err, "failed to fetch TLS certificate from %q", ServiceServingCertCAFile)
		}
	}

	return tlsCert, insecureTLS, nil
}

// Allow overriding this function for unit tests to mock the admin ops api
var genObjectStoreHTTPClientFunc = genObjectStoreHTTPClient

func genObjectStoreHTTPClient(objContext *Context, spec *cephv1.ObjectStoreSpec) (*http.Client, []byte, error) {
	nsName := controller.NsName(objContext.clusterInfo.Namespace, objContext.Name)
	c := &http.Client{}
	tlsCert := []byte{}
	if spec.IsTLSEnabled() {
		var err error
		tlsCert, insecureTLS, err := GetTlsCaCert(objContext, spec)
		if err != nil {
			return nil, tlsCert, errors.Wrapf(err, "failed to fetch CA cert to establish TLS connection with object store %q", nsName)
		}
		c.Transport = BuildTransportTLS(tlsCert, insecureTLS)
	}
	return c, tlsCert, nil
}

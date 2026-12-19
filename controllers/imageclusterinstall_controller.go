/*
Copyright 2023.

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

package controllers

import (
	"bytes"
	"context"

	// These are required for image parsing to work correctly with digest-based pull specs
	// See: https://github.com/opencontainers/go-digest/blob/v1.0.0/README.md#usage
	_ "crypto/sha256"
	_ "crypto/sha512"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
	corev1 "k8s.io/api/core/v1"
	k8sapierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	k8serrors "k8s.io/apimachinery/pkg/util/errors"
	utilrand "k8s.io/apimachinery/pkg/util/rand"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/containers/image/v5/docker/reference"
	"github.com/google/uuid"
	bmh_v1alpha1 "github.com/metal3-io/baremetal-operator/apis/metal3.io/v1alpha1"
	hivev1 "github.com/openshift/hive/apis/hive/v1"
	"github.com/sirupsen/logrus"

	"github.com/openshift/image-based-install-operator/api/v1alpha1"
	"github.com/openshift/image-based-install-operator/internal/credentials"
	"github.com/openshift/image-based-install-operator/internal/filelock"
	"github.com/openshift/image-based-install-operator/internal/installer"
	"github.com/openshift/image-based-install-operator/internal/monitor"
)

type ImageClusterInstallReconcilerOptions struct {
	ServiceName             string        `envconfig:"SERVICE_NAME"`
	ServiceNamespace        string        `envconfig:"SERVICE_NAMESPACE"`
	ServicePort             string        `envconfig:"SERVICE_PORT"`
	ServiceScheme           string        `envconfig:"SERVICE_SCHEME"`
	DataDir                 string        `envconfig:"DATA_DIR" default:"/data"`
	MaxConcurrentReconciles int           `envconfig:"MAX_CONCURRENT_RECONCILES" default:"1"`
	DataImageCoolDownPeriod time.Duration `envconfig:"DATA_IMAGE_COOLDOWN_PERIOD" default:"1s"`
}

// ImageClusterInstallReconciler reconciles a ImageClusterInstall object
type ImageClusterInstallReconciler struct {
	client.Client
	credentials.Credentials
	Log             logrus.FieldLogger
	Scheme          *runtime.Scheme
	Options         *ImageClusterInstallReconcilerOptions
	BaseURL         string
	NoncachedClient client.Reader
	Installer       installer.Installer
}

type imagePullSecret struct {
	Auths map[string]map[string]any `json:"auths"`
}

const (
	detachedAnnotation      = "baremetalhost.metal3.io/detached"
	detachedAnnotationValue = "imageclusterinstall-controller"
	inspectAnnotation       = "inspect.metal3.io"
	rebootAnnotation        = "reboot.metal3.io"
	// dataImageOwnerAnnotation records the ImageClusterInstall (namespace/name) that created a DataImage.
	dataImageOwnerAnnotation     = "imageclusterinstall." + v1alpha1.Group + "/owner"
	rebootAnnotationValue        = ""
	ibioManagedBMH               = "image-based-install-managed"
	ClusterConfigDir             = "cluster-configuration"
	extraManifestsDir            = "extra-manifests"
	nmstateSecretKey             = "nmstate"
	clusterInstallFinalizerName  = "imageclusterinstall." + v1alpha1.Group + "/deprovision"
	caBundleFileName             = "tls-ca-bundle.pem"
	imageBasedInstallInvoker     = "image-based-install"
	invokerCMFileName            = "invoker-cm.yaml"
	installTimeoutAnnotation     = "imageclusterinstall." + v1alpha1.Group + "/install-timeout"
	backupLabel                  = "cluster.open-cluster-management.io/backup"
	backupLabelValue             = "true"
	imageBasedConfigFilename     = "image-based-config.yaml"
	installConfigFilename        = "install-config.yaml"
	authDir                      = "auth"
	kubeAdminFile                = "kubeadmin-password"
	FilesDir                     = "files"
	IsoName                      = "imagebasedconfig.iso"
	restoreStatusAnnotation      = "velero.io/restore-status"
	restoreStatusAnnotationValue = "true"
	restoreSourceLabel           = "velero.io/restore-name"
	postCleanupAnnotation        = "imageclusterinstall." + v1alpha1.Group + "/post-cleanup"
	postCleanupAnnotationValue   = "true"
)

//+kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups="",resources=configmaps,verbs=get;list;watch;update;patch
//+kubebuilder:rbac:groups=extensions.hive.openshift.io,resources=imageclusterinstalls,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=extensions.hive.openshift.io,resources=imageclusterinstalls/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=extensions.hive.openshift.io,resources=imageclusterinstalls/finalizers,verbs=update
//+kubebuilder:rbac:groups=metal3.io,resources=baremetalhosts,verbs=get;list;watch;update;patch
//+kubebuilder:rbac:groups=metal3.io,resources=baremetalhosts/finalizers,verbs=update
//+kubebuilder:rbac:groups=hive.openshift.io,resources=clusterdeployments,verbs=get;list;watch;update;patch
//+kubebuilder:rbac:groups=hive.openshift.io,resources=clusterdeployments/finalizers,verbs=update
//+kubebuilder:rbac:groups=hive.openshift.io,resources=clusterimagesets,verbs=get;list;watch
//+kubebuilder:rbac:groups=metal3.io,resources=dataimages,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=config.openshift.io,resources=apiservers,verbs=get;list;watch

func (r *ImageClusterInstallReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := r.Log.WithFields(logrus.Fields{"name": req.Name, "namespace": req.Namespace})
	log.Info("Running reconcile ...")
	defer log.Info("Reconcile complete")

	ici := &v1alpha1.ImageClusterInstall{}
	if err := r.Get(ctx, req.NamespacedName, ici); err != nil {
		if k8sapierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, fmt.Errorf("failed to get ImageClusterInstall %s: %w", req.NamespacedName, err)
	}

	if res, stop, err := r.handleFinalizer(ctx, log, ici); !res.IsZero() || stop || err != nil {
		if err != nil {
			log.Error(err)
		}
		return res, err
	}

	var cd *hivev1.ClusterDeployment
	if ici.Spec.ClusterDeploymentRef != nil && ici.Spec.ClusterDeploymentRef.Name != "" {
		var err error
		cd, err = r.getCD(ctx, ici)
		if err != nil {
			log.Error(err)
		}
	}

	r.labelReferencedObjectsForBackup(ctx, log, ici, cd)

	// Nothing to do if the installation is complete, except perform cleanup on ICIs with the post-cleanup annotation
	if InstallationCompleted(ici) {
		res, err := handlePostCleanup(ctx, r.Client, log, ici)
		if err != nil {
			log.WithError(err).Error("failed to perform post-cleanup for completed ImageClusterInstall")
			return ctrl.Result{}, err
		}
		return res, nil
	}

	// Nothing to do if the installation process started and the config.iso exists
	if r.startedInstallIsServed(ctx, ici, log) {
		return ctrl.Result{}, nil
	}

	if iciIsBeingRestored(ici) {
		log.Info("Waiting for status restore")
		return ctrl.Result{}, nil
	}

	if err := r.ensureRestoreStatusAnnotation(ctx, ici); err != nil {
		log.Errorf("Failed to ensure restore status annotation: %s", err)
		return ctrl.Result{}, err
	}

	if err := r.initializeConditions(ctx, ici); err != nil {
		log.Errorf("Failed to initialize conditions: %s", err)
		return ctrl.Result{}, err
	}

	cond := hivev1.ClusterInstallCondition{
		Type:    hivev1.ClusterInstallRequirementsMet,
		Status:  corev1.ConditionFalse,
		Reason:  "Unknown",
		Message: "Unknown",
	}
	defer func() {
		r.setRequirementsMetCondition(ctx, ici, cond.Status, cond.Reason, cond.Message)
	}()

	// 1. Config validation phase
	// Possible reasons for not meeting requirements and exiting reconcile:
	// - ConfigurationPending (default): it's either the user needs to complete the ImageClusterInstall definition, or some of
	//   referenced resources (CD or BMH) are not available yet. In both cases the reconcile ends, and will be triggered again
	//   when the problem is resolved.
	// - ConfigurationFailed: sets this reason when AutomatedCleaningMode cannot be modified in BMH, or when another
	//   ImageClusterInstall uses the BMH (requeue after 1m).
	cond.Reason = v1alpha1.ConfigurationPendingReason
	bmh, err := r.validateConfiguration(ctx, ici, cd, &cond, log)
	if err == nil && cond.Reason == v1alpha1.ConfigurationFailedReason {
		// Another ImageClusterInstall uses the host. Releasing it may not change the host, so check again later.
		return ctrl.Result{RequeueAfter: time.Minute}, nil
	}
	if cd == nil || bmh == nil || err != nil {
		return ctrl.Result{}, err
	}

	// 2. Host validation phase
	// Possible reasons for not meeting requirements and exiting reconcile:
	// - HostValidationPending: if BMH provisioning or hardware inspection is not ready yet, reconcile is requeued for 30s later.
	// - HostValidationFailed (default): in case of any errors or invalid BMH configuration the reconcile ends here.
	// Default is HostValidationFailedReason but validateBMH() can change this to HostValidationPendingReason
	cond.Reason = v1alpha1.HostValidationFailedReason
	res, err := r.validateHost(ctx, ici, bmh, &cond, log)
	if !res.IsZero() || err != nil {
		return res, err
	}

	if err := r.setClusterInstallMetadata(ctx, log, ici, cd); err != nil { //nolint:govet // shadow: err in if scope
		cond.Message = "failed to set ClusterMetaData in ImageClusterInstall"
		log.Error(err)
		return ctrl.Result{}, err
	}

	// 3. Image creation phase
	// Possible reasons for not meeting requirements and exiting reconcile:
	// - ImageCreationPending: when lock cannot be acquired, reconcile gets requeued for 5s later to try again.
	// - ImageCreationFailed (default): any other unexpected error stops the reconcile loop with this reason.
	cond.Reason = v1alpha1.ImageCreationFailedReason
	imageUrl, res, err := r.createImage(ctx, ici, bmh, cd, &cond, log)
	if !res.IsZero() || err != nil {
		return res, err
	}

	// 4. Host configuration phase
	// Possible reasons for not meeting requirements and exiting reconcile:
	// - HostConfigurationPending: sets this reason in following scenarios:
	//   > earlier DataImage instance is still being deleted for some reason (requeue after 30s)
	//   > current DataImage was just created less than a second ago so BMO might not be notified yet (requeue after 1s)
	//   > image-based-install-managed annotation is not set yet in BMH (no requeue)
	// - HostConfigurationFailed (default): any unexpected errors during this phase will lead to this reason and finish reconcile.
	cond.Reason = v1alpha1.HostConfigurationFailedReason
	continueReconcile, res, err := r.configureHost(ctx, ici, imageUrl, bmh, &cond, log)
	if !continueReconcile || !res.IsZero() || err != nil {
		return res, err
	}

	// Requirements met, host configured
	cond.Status = corev1.ConditionTrue
	cond.Reason = v1alpha1.HostConfigurationSucceededReason
	cond.Message = "configuration image is attached to the referenced host"

	return ctrl.Result{}, nil
}

// startedInstallIsServed reports whether the installation has started and its image can still be served.
func (r *ImageClusterInstallReconciler) startedInstallIsServed(ctx context.Context, ici *v1alpha1.ImageClusterInstall, log logrus.FieldLogger) bool {
	if ici.Status.BootTime.IsZero() {
		return false
	}
	cond := findCondition(ici.Status.Conditions, hivev1.ClusterInstallRequirementsMet)
	if cond != nil && cond.Status == corev1.ConditionFalse {
		r.setRequirementsMetCondition(ctx, ici,
			corev1.ConditionTrue,
			v1alpha1.HostConfigurationSucceededReason,
			"configuration image is attached to the referenced host")
	}
	namespacesDir := filepath.Join(r.Options.DataDir, "namespaces")
	clusterConfigDir := GetClusterConfigDir(namespacesDir, ici.Namespace, string(ici.UID))
	// The image is not served without its token file, so go on to write that file if it is missing.
	if verifyIsoAndAuthExists(clusterConfigDir) && fileExists(ImageTokenPath(namespacesDir, ici.Namespace, string(ici.UID))) {
		return true
	}
	log.Info("Running reconcile for ici with bootTime set")
	return false
}

func GetClusterConfigDir(namespacesDir, namespace, uid string) string {
	return filepath.Join(namespacesDir, namespace, uid, FilesDir, ClusterConfigDir)
}

func (r *ImageClusterInstallReconciler) validateConfiguration(
	ctx context.Context,
	ici *v1alpha1.ImageClusterInstall,
	cd *hivev1.ClusterDeployment,
	cond *hivev1.ClusterInstallCondition,
	log logrus.FieldLogger,
) (*bmh_v1alpha1.BareMetalHost, error) {
	if cd == nil {
		if ici.Spec.ClusterDeploymentRef == nil || ici.Spec.ClusterDeploymentRef.Name == "" {
			cond.Message = "ClusterDeploymentRef is unset"
			log.Error(errors.New(cond.Message))
			return nil, nil
		}

		// in this case error would have been logged when cd couldn't be queried earlier in Reconcile so just set the Message here
		cond.Message = fmt.Sprintf("failed to get ClusterDeployment %s/%s", ici.Namespace, ici.Spec.ClusterDeploymentRef.Name)
		return nil, nil
	}

	if ici.Spec.BareMetalHostRef == nil || ici.Spec.BareMetalHostRef.Name == "" {
		cond.Message = "BareMetalHostRef is unset"
		log.Error(errors.New(cond.Message))
		return nil, nil
	}

	bmh, err := getBMH(ctx, r.Client, ici.Spec.BareMetalHostRef)
	if err != nil {
		cond.Message = fmt.Sprintf("failed to get BareMetalHost %s/%s", ici.Spec.BareMetalHostRef.Namespace, ici.Spec.BareMetalHostRef.Name)
		log.Error(err)
		return nil, nil
	}

	// Leave the host alone if another ImageClusterInstall uses it.
	otherUser, err := r.otherHostUser(ctx, ici)
	if err != nil {
		return nil, err
	}
	if otherUser != "" {
		cond.Reason = v1alpha1.ConfigurationFailedReason
		cond.Message = fmt.Sprintf("BareMetalHost %s/%s is already used by %s", bmh.Namespace, bmh.Name, otherUser)
		log.Error(cond.Message)
		return nil, nil
	}

	// AutomatedCleaningMode is set at the beginning of this flow because we don't want ironic to format the disk
	if bmh.Spec.AutomatedCleaningMode != bmh_v1alpha1.CleaningModeDisabled {
		patch := client.MergeFrom(bmh.DeepCopy())
		bmh.Spec.AutomatedCleaningMode = bmh_v1alpha1.CleaningModeDisabled
		log.Infof("Disable automated cleaning mode for BareMetalHost (%s/%s)", bmh.Name, bmh.Namespace)
		if err := r.Patch(ctx, bmh, patch); err != nil {
			cond.Reason = v1alpha1.ConfigurationFailedReason
			cond.Message = fmt.Sprintf("failed to disable automated cleaning mode for BareMetalHost %s/%s", bmh.Namespace, bmh.Name)
			log.WithError(err).Error(cond.Message)
			return nil, fmt.Errorf("%s: %w", cond.Message, err)
		}
	}

	return bmh, nil
}

func (r *ImageClusterInstallReconciler) validateHost(
	ctx context.Context,
	ici *v1alpha1.ImageClusterInstall,
	bmh *bmh_v1alpha1.BareMetalHost,
	cond *hivev1.ClusterInstallCondition,
	log logrus.FieldLogger,
) (ctrl.Result, error) {

	if res, err := r.validateBMH(ici, bmh, cond); !res.IsZero() || err != nil {
		return res, err
	}

	if !bmh.Spec.ExternallyProvisioned {
		log.Infof("Setting BareMetalHost (%s/%s) ExternallyProvisioned spec", bmh.Namespace, bmh.Name)
		patch := client.MergeFrom(bmh.DeepCopy())
		bmh.Spec.ExternallyProvisioned = true
		if err := r.Patch(ctx, bmh, patch); err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to set ExternallyProvisioned on BareMetalHost %s/%s: %w", bmh.Namespace, bmh.Name, err)
		}

	}

	return ctrl.Result{}, nil
}

func (r *ImageClusterInstallReconciler) createImage(
	ctx context.Context,
	ici *v1alpha1.ImageClusterInstall,
	bmh *bmh_v1alpha1.BareMetalHost,
	cd *hivev1.ClusterDeployment,
	cond *hivev1.ClusterInstallCondition,
	log logrus.FieldLogger,
) (string, ctrl.Result, error) {

	res, err := r.writeInputData(ctx, log, ici, cd, bmh)
	if !res.IsZero() || err != nil {
		if err != nil {
			cond.Reason = v1alpha1.ImageCreationFailedReason
			cond.Message = "failed to create image"
			log.Error(err)
		} else {
			cond.Reason = v1alpha1.ImageCreationPendingReason
			cond.Message = "could not acquire lock for image data"
		}
		return "", res, err
	}

	imageUrl, err := r.configImageURL(ctx, ici, bmh)
	if err != nil {
		cond.Message = "failed to create image url"
		log.WithError(err).Error(cond.Message)
		return "", ctrl.Result{}, err
	}

	return imageUrl, ctrl.Result{}, nil
}

func (r *ImageClusterInstallReconciler) configureHost(
	ctx context.Context,
	ici *v1alpha1.ImageClusterInstall,
	imageUrl string,
	bmh *bmh_v1alpha1.BareMetalHost,
	cond *hivev1.ClusterInstallCondition,
	log logrus.FieldLogger,
) (bool, ctrl.Result, error) {

	continueReconcile := false

	dataImage, res, err := r.ensureBMHDataImage(ctx, log, ici, bmh, imageUrl)
	if !res.IsZero() {
		cond.Reason = v1alpha1.HostConfigurationPendingReason
		cond.Message = "previous DataImage is being deleted"
		return continueReconcile, res, nil
	}
	if err != nil {
		cond.Message = "failed to create BareMetalHost DataImage"
		log.WithError(err).Error(cond.Message)
		return continueReconcile, ctrl.Result{}, err
	}

	if dataImage.ObjectMeta.CreationTimestamp.Time.Add(r.Options.DataImageCoolDownPeriod).After(time.Now()) {
		// in case the dataImage was created less than a second ago requeue to allow BMO some time to get
		// notified about the newly created DataImage before adding the reboot annotation in updateBMHProvisioningState
		cond.Reason = v1alpha1.HostConfigurationPendingReason
		cond.Message = "waiting for DataImage to cool down"
		return continueReconcile, ctrl.Result{RequeueAfter: r.Options.DataImageCoolDownPeriod}, nil
	}

	if err := r.updateBMHProvisioningState(ctx, log, bmh, dataImage); err != nil {
		cond.Message = "failed to update BareMetalHost provisioning state"
		log.WithError(err).Error(cond.Message)
		return continueReconcile, ctrl.Result{}, err
	}
	if !annotationExists(&bmh.ObjectMeta, ibioManagedBMH) {
		// TODO: consider replacing this condition with `dataDisk.Status.AttachedImage`
		cond.Reason = v1alpha1.HostConfigurationPendingReason
		cond.Message = fmt.Sprintf("waiting for BMH provisioning state to be StateAvailable or StateExternallyProvisioned, current state is: %s", bmh.Status.Provisioning.State)
		log.Info(cond.Message)
		return continueReconcile, ctrl.Result{}, nil
	}

	if ici.Status.BareMetalHostRef == nil {
		patch := client.MergeFrom(ici.DeepCopy())
		ici.Status.BareMetalHostRef = ici.Spec.BareMetalHostRef.DeepCopy()
		if ici.Status.BootTime.IsZero() {
			ici.Status.BootTime = metav1.Now()
		}
		log.Info("Setting Status.BareMetalHostRef and installation starting condition")
		if err := r.Status().Patch(ctx, ici, patch); err != nil {
			cond.Message = "failed to set Status.BareMetalHostRef"
			log.WithError(err).Error(cond.Message)
			return continueReconcile, ctrl.Result{}, fmt.Errorf("%s: %w", cond.Message, err)
		}
	}

	continueReconcile = true
	return continueReconcile, ctrl.Result{}, nil
}

func (r *ImageClusterInstallReconciler) validateBMH(
	ici *v1alpha1.ImageClusterInstall,
	bmh *bmh_v1alpha1.BareMetalHost,
	cond *hivev1.ClusterInstallCondition) (ctrl.Result, error) {

	// Skip validations in case of the state is Externally Provisioned as it will not be inspected
	if bmh.Spec.ExternallyProvisioned {
		r.Log.Infof("Skipping hardware validation for BareMetalHost %s/%s, externally provisioned", bmh.Namespace, bmh.Name)
		return ctrl.Result{}, nil
	}

	// no need to validate if inspect annotation is disabled
	if bmh.ObjectMeta.Annotations != nil && !isInspectionEnabled(bmh) {
		r.Log.Infof("Skipping hardware validation for BareMetalHost %s/%s, inspection is disabled", bmh.Namespace, bmh.Name)
		return ctrl.Result{}, nil
	}

	// requeue in case of provisioning not ready
	if bmh.Status.Provisioning.State != bmh_v1alpha1.StateAvailable {
		cond.Message = fmt.Sprintf("BareMetalHost (%s/%s) provisioning state is: %s, waiting for %s", bmh.Namespace, bmh.Name, bmh.Status.Provisioning.State, bmh_v1alpha1.StateAvailable)
		cond.Reason = v1alpha1.HostValidationPendingReason
		r.Log.Info(cond.Message)
		return ctrl.Result{RequeueAfter: 30 * time.Second}, nil
	}

	// requeue in case of BMH inspection is not ready yet
	if bmh.Status.HardwareDetails == nil {
		cond.Message = fmt.Sprintf("hardware details not found for BareMetalHost %s/%s", bmh.Namespace, bmh.Name)
		cond.Reason = v1alpha1.HostValidationPendingReason
		r.Log.Info(cond.Message)
		return ctrl.Result{RequeueAfter: 30 * time.Second}, nil
	}

	// do not requeue in case of invalid BMH
	err := r.validateBMHMachineNetworks(ici.Spec.MachineNetwork, ici.Spec.MachineNetworks, *bmh.Status.HardwareDetails)
	if err != nil {
		cond.Message = err.Error()
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, nil
}

func (r *ImageClusterInstallReconciler) validateBMHMachineNetworks(
	legacyMachineNetwork string,
	machineNetworks []v1alpha1.MachineNetworkEntry,
	hwDetails bmh_v1alpha1.HardwareDetails) error {

	effectiveNetworks, err := getEffectiveMachineNetworksCIDRs(legacyMachineNetwork, machineNetworks, r.Log)
	if err != nil {
		return err
	}
	if len(effectiveNetworks) == 0 {
		return nil
	}

	if len(effectiveNetworks) == 1 {
		// Single-stack: check if any NIC has an IP in the machine network
		for _, nic := range hwDetails.NIC {
			if nic.IP == "" {
				continue
			}
			inCIDR, _ := ipInCidr(nic.IP, effectiveNetworks[0])
			if inCIDR {
				return nil
			}
		}
		return fmt.Errorf("bmh host doesn't have any nic with ip in provided machineNetwork %v", effectiveNetworks[0])
	}

	// Dual-stack: need to find a NIC that has both IPv4 and IPv6 addresses
	// in the corresponding machine networks
	return r.validateDualStackMachineNetworks(effectiveNetworks, hwDetails.NIC)
}

// validateDualStackMachineNetworks validates that there's a NIC with both
// IPv4 and IPv6 addresses in their corresponding machine networks
func (r *ImageClusterInstallReconciler) validateDualStackMachineNetworks(networks []string, nics []bmh_v1alpha1.NIC) error {
	var ipv4Networks, ipv6Networks []string
	for _, network := range networks {
		if isIPv4CIDR(network) {
			ipv4Networks = append(ipv4Networks, network)
		} else {
			ipv6Networks = append(ipv6Networks, network)
		}
	}

	if len(ipv4Networks) == 0 || len(ipv6Networks) == 0 {
		return fmt.Errorf("dual-stack configuration requires both IPv4 and IPv6 machine networks, got IPv4: %v, IPv6: %v", ipv4Networks, ipv6Networks)
	}

	nicsByMAC := make(map[string][]bmh_v1alpha1.NIC)
	for _, nic := range nics {
		if nic.MAC != "" && nic.IP != "" {
			nicsByMAC[nic.MAC] = append(nicsByMAC[nic.MAC], nic)
		}
	}

	for _, macNics := range nicsByMAC {
		hasIPv4InNetwork := false
		hasIPv6InNetwork := false

		for _, nic := range macNics {
			for _, ipv4Net := range ipv4Networks {
				if inCIDR, _ := ipInCidr(nic.IP, ipv4Net); inCIDR {
					hasIPv4InNetwork = true
					break
				}
			}

			for _, ipv6Net := range ipv6Networks {
				if inCIDR, _ := ipInCidr(nic.IP, ipv6Net); inCIDR {
					hasIPv6InNetwork = true
					break
				}
			}

			if hasIPv4InNetwork && hasIPv6InNetwork {
				return nil
			}
		}
	}

	return fmt.Errorf("bmh host doesn't have a nic with both IPv4 and IPv6 addresses in the provided dual-stack machineNetworks. IPv4 networks: %v, IPv6 networks: %v", ipv4Networks, ipv6Networks)
}

// isIPv4CIDR determines if a CIDR string represents an IPv4 network
func isIPv4CIDR(cidr string) bool {
	_, ipNet, err := net.ParseCIDR(cidr)
	if err != nil {
		return false
	}
	return ipNet.IP.To4() != nil
}

// getEffectiveMachineNetworksCIDRs returns the effective machine network CIDRs.
// If both MachineNetwork and MachineNetworks are specified, MachineNetwork should match
// the first element of MachineNetworks.
func getEffectiveMachineNetworksCIDRs(
	legacyMachineNetwork string,
	machineNetworks []v1alpha1.MachineNetworkEntry,
	log logrus.FieldLogger,
) ([]string, error) {
	if len(machineNetworks) > 0 {
		if legacyMachineNetwork != "" {
			first := machineNetworks[0].CIDR
			if legacyMachineNetwork != first {
				return nil, fmt.Errorf("MachineNetwork (%s) does not match the first MachineNetworks entry (%s)", legacyMachineNetwork, first)
			}
		}
		networks := make([]string, len(machineNetworks))
		for i, network := range machineNetworks {
			networks[i] = network.CIDR
		}
		return networks, nil
	}

	if legacyMachineNetwork != "" {
		log.Infof("Using legacy MachineNetwork field '%s' - consider migrating to MachineNetworks field", legacyMachineNetwork)
		return []string{legacyMachineNetwork}, nil
	}

	return nil, nil
}

func (r *ImageClusterInstallReconciler) mapBMHToICI(ctx context.Context, obj client.Object) []reconcile.Request {
	bmh := &bmh_v1alpha1.BareMetalHost{}
	bmhName := obj.GetName()
	bmhNamespace := obj.GetNamespace()

	if err := r.Get(ctx, types.NamespacedName{Name: bmhName, Namespace: bmhNamespace}, bmh); err != nil {
		return []reconcile.Request{}
	}
	listOptions := []client.ListOption{
		client.MatchingFields{
			".spec.bareMetalHostRef.name":      bmhName,
			".spec.bareMetalHostRef.namespace": bmhNamespace},
	}
	iciList := &v1alpha1.ImageClusterInstallList{}
	if err := r.List(ctx, iciList, listOptions...); err != nil {
		return []reconcile.Request{}
	}
	if len(iciList.Items) == 0 {
		return []reconcile.Request{}
	}

	var requests []reconcile.Request
	for _, ici := range iciList.Items {
		// Create a request only if the installation hasn't started
		if ici.Status.BootTime.IsZero() {
			req := reconcile.Request{
				NamespacedName: types.NamespacedName{
					Namespace: ici.Namespace,
					Name:      ici.Name,
				},
			}
			requests = append(requests, req)
		}
	}
	if len(requests) > 1 {
		r.Log.Errorf("found multiple ImageClusterInstalls referencing BaremetalHost %s/%s", bmhNamespace, bmhName)
	}
	if len(requests) > 0 {
		r.Log.Debugf("reconcile ImageClusterInstall triggered by BaremetalHost %s/%s", bmhNamespace, bmhName)
	}
	return requests
}

func (r *ImageClusterInstallReconciler) mapCDToICI(ctx context.Context, obj client.Object) []reconcile.Request {
	cdName := obj.GetName()
	cdNamespace := obj.GetNamespace()

	cd := &hivev1.ClusterDeployment{}
	if err := r.Get(ctx, types.NamespacedName{Name: cdName, Namespace: cdNamespace}, cd); err != nil {
		return []reconcile.Request{}
	}

	if cd.Spec.ClusterInstallRef != nil &&
		cd.Spec.ClusterInstallRef.Group == v1alpha1.Group &&
		cd.Spec.ClusterInstallRef.Kind == "ImageClusterInstall" {
		r.Log.Debugf("reconcile ImageClusterInstall triggered by ClusterDeployment %s/%s", cdNamespace, cdName)
		return []reconcile.Request{{
			NamespacedName: types.NamespacedName{
				Namespace: cdNamespace,
				Name:      cd.Spec.ClusterInstallRef.Name,
			},
		}}
	}

	return []reconcile.Request{}
}

func (r *ImageClusterInstallReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if err := r.addIndexforBaremetalHostRef(mgr); err != nil {
		return err
	}
	r.Log.Infof("Setting up controller ImageClusterInstallReconciler with %d concurrent reconciles", r.Options.MaxConcurrentReconciles)
	if err := ctrl.NewControllerManagedBy(mgr).
		Named("ImageClusterInstallReconciler").
		WithOptions(controller.Options{MaxConcurrentReconciles: r.Options.MaxConcurrentReconciles}).
		For(&v1alpha1.ImageClusterInstall{}).
		Watches(&bmh_v1alpha1.BareMetalHost{}, handler.EnqueueRequestsFromMapFunc(r.mapBMHToICI)).
		Watches(&hivev1.ClusterDeployment{}, handler.EnqueueRequestsFromMapFunc(r.mapCDToICI)).
		Complete(r); err != nil {
		return fmt.Errorf("failed to set up the ImageClusterInstallReconciler controller: %w", err)
	}
	return nil
}

func (r *ImageClusterInstallReconciler) addIndexforBaremetalHostRef(mgr ctrl.Manager) error {
	if err := mgr.GetFieldIndexer().IndexField(context.TODO(), &v1alpha1.ImageClusterInstall{}, ".spec.bareMetalHostRef.name", func(rawObj client.Object) []string {
		ici, ok := rawObj.(*v1alpha1.ImageClusterInstall)
		if !ok || ici.Spec.BareMetalHostRef == nil {
			return nil
		}
		return []string{ici.Spec.BareMetalHostRef.Name}
	}); err != nil {
		return fmt.Errorf("failed to index ImageClusterInstalls by .spec.bareMetalHostRef.name: %w", err)
	}
	if err := mgr.GetFieldIndexer().IndexField(context.TODO(), &v1alpha1.ImageClusterInstall{}, ".spec.bareMetalHostRef.namespace", func(rawObj client.Object) []string {
		ici, ok := rawObj.(*v1alpha1.ImageClusterInstall)
		if !ok || ici.Spec.BareMetalHostRef == nil {
			return nil
		}
		return []string{ici.Spec.BareMetalHostRef.Namespace}
	}); err != nil {
		return fmt.Errorf("failed to index ImageClusterInstalls by .spec.bareMetalHostRef.namespace: %w", err)
	}
	return nil
}

func isInspectionEnabled(bmh *bmh_v1alpha1.BareMetalHost) bool {
	if bmh.ObjectMeta.Annotations != nil && bmh.ObjectMeta.Annotations[inspectAnnotation] != "disabled" {
		return true
	}

	return false
}

func (r *ImageClusterInstallReconciler) updateBMHProvisioningState(ctx context.Context, log logrus.FieldLogger, bmh *bmh_v1alpha1.BareMetalHost, dataImage *bmh_v1alpha1.DataImage) error {
	patch := client.MergeFrom(bmh.DeepCopy())

	if annotationExists(&bmh.ObjectMeta, ibioManagedBMH) {
		return nil
	}

	if bmh.Status.Provisioning.State != bmh_v1alpha1.StateAvailable && bmh.Status.Provisioning.State != bmh_v1alpha1.StateExternallyProvisioned {
		return nil
	}
	log.Infof("BareMetalHost %s/%s PoweredOn status is: %t", bmh.Namespace, bmh.Name, bmh.Status.PoweredOn)
	if !bmh.Spec.Online {
		bmh.Spec.Online = true
		log.Infof("Setting BareMetalHost (%s/%s) spec.Online to true", bmh.Namespace, bmh.Name)
	}
	if dataImage.Status.AttachedImage.URL == "" && !setAnnotationIfNotExists(&bmh.ObjectMeta, rebootAnnotation, rebootAnnotationValue) {
		// Reboot host so we will reboot into disk
		// Note that if the node was powered off the annotation will be removed upon boot (it will not reboot twice).
		log.Infof("Adding reboot annotations to BareMetalHost (%s/%s)", bmh.Namespace, bmh.Name)
	}
	setAnnotationIfNotExists(&bmh.ObjectMeta, ibioManagedBMH, "")
	if err := r.Patch(ctx, bmh, patch); err != nil {
		return fmt.Errorf("failed to patch BareMetalHost %s/%s: %w", bmh.Namespace, bmh.Name, err)
	}

	return nil
}

// ensureBMHDataImage will create a dataImage with the URL for the config ISO if dataImage didn't exist
// or return the existing dataImage if it does.
func (r *ImageClusterInstallReconciler) ensureBMHDataImage(
	ctx context.Context,
	log logrus.FieldLogger,
	ici *v1alpha1.ImageClusterInstall,
	bmh *bmh_v1alpha1.BareMetalHost,
	url string) (*bmh_v1alpha1.DataImage, ctrl.Result, error) {
	dataImage, err := getDataImage(ctx, r.Client, bmh.Namespace, bmh.Name)
	if err == nil {
		if !dataImage.ObjectMeta.DeletionTimestamp.IsZero() {
			log.Errorf("dataImage %s/%s already exists but is being deleted, probably leftover from previous installation", bmh.Namespace, bmh.Name)
			return dataImage, ctrl.Result{RequeueAfter: 30 * time.Second}, nil
		}
		if !dataImageOwnedBy(dataImage, ici) {
			return nil, ctrl.Result{}, fmt.Errorf("dataImage %s/%s belongs to another ImageClusterInstall", bmh.Namespace, bmh.Name)
		}
		return dataImage, ctrl.Result{}, nil
	}

	if err != nil && !k8sapierrors.IsNotFound(err) {
		return dataImage, ctrl.Result{}, err
	}
	log.Infof("creating new dataImage for BareMetalHost (%s/%s)", bmh.Name, bmh.Namespace)
	// Name and namespace must match the ones in BMH
	dataImage = &bmh_v1alpha1.DataImage{
		ObjectMeta: metav1.ObjectMeta{
			Name:        bmh.Name,
			Namespace:   bmh.Namespace,
			Annotations: map[string]string{dataImageOwnerAnnotation: ici.Namespace + "/" + ici.Name},
		},
		Spec: bmh_v1alpha1.DataImageSpec{
			URL: url,
		},
	}
	err = controllerutil.SetControllerReference(bmh, dataImage, r.Client.Scheme())
	if err != nil {
		return dataImage, ctrl.Result{}, fmt.Errorf("failed to set controller reference for dataImage due to %w", err)
	}
	setBackupLabel(dataImage)

	err = r.Create(ctx, dataImage)
	if err != nil {
		return dataImage, ctrl.Result{}, fmt.Errorf("failed to create dataImage due to %w", err)
	}

	dataImage, err = getDataImage(ctx, r.Client, bmh.Namespace, bmh.Name)
	return dataImage, ctrl.Result{}, err
}

func (r *ImageClusterInstallReconciler) getCD(ctx context.Context, ici *v1alpha1.ImageClusterInstall) (*hivev1.ClusterDeployment, error) {
	clusterDeployment := &hivev1.ClusterDeployment{}
	cdKey := types.NamespacedName{
		Namespace: ici.Namespace,
		Name:      ici.Spec.ClusterDeploymentRef.Name,
	}
	if err := r.Get(ctx, cdKey, clusterDeployment); err != nil {
		return nil, fmt.Errorf("failed to get ClusterDeployment %s: %w", cdKey, err)
	}
	return clusterDeployment, nil
}

func setBackupLabel(obj client.Object) bool {
	labels := obj.GetLabels()
	if labels == nil {
		labels = make(map[string]string)
	}
	if labels[backupLabel] == backupLabelValue {
		return false
	}

	labels[backupLabel] = backupLabelValue
	obj.SetLabels(labels)
	return true
}

func (r *ImageClusterInstallReconciler) labelConfigMapForBackup(ctx context.Context, key types.NamespacedName) error {
	cm := &corev1.ConfigMap{}
	if err := r.Get(ctx, key, cm); err != nil {
		return fmt.Errorf("failed to get ConfigMap %s: %w", key, err)
	}

	patch := client.MergeFrom(cm.DeepCopy())
	if setBackupLabel(cm) {
		if err := r.Patch(ctx, cm, patch); err != nil {
			return fmt.Errorf("failed to patch ConfigMap %s: %w", key, err)
		}
	}
	return nil
}

func (r *ImageClusterInstallReconciler) labelSecretForBackup(ctx context.Context, key types.NamespacedName) error {
	secret := &corev1.Secret{}
	if err := r.NoncachedClient.Get(ctx, key, secret); err != nil {
		return fmt.Errorf("failed to get Secret %s: %w", key, err)
	}

	patch := client.MergeFrom(secret.DeepCopy())
	if setBackupLabel(secret) {
		if err := r.Patch(ctx, secret, patch); err != nil {
			return fmt.Errorf("failed to patch Secret %s: %w", key, err)
		}
	}
	return nil
}

func (r *ImageClusterInstallReconciler) labelBMHForBackup(ctx context.Context, bmhRef *v1alpha1.BareMetalHostReference) error {
	bmh, err := getBMH(ctx, r.Client, bmhRef)
	if err != nil {
		return err
	}

	patch := client.MergeFrom(bmh.DeepCopy())
	if setBackupLabel(bmh) {
		if err := r.Patch(ctx, bmh, patch); err != nil {
			return fmt.Errorf("failed to patch BareMetalHost %s/%s: %w", bmh.Namespace, bmh.Name, err)
		}
	}
	return nil
}

func (r *ImageClusterInstallReconciler) labelDataImageForBackup(ctx context.Context, bmhRef *v1alpha1.BareMetalHostReference) error {
	dataImage, err := getDataImage(ctx, r.Client, bmhRef.Namespace, bmhRef.Name)
	if err != nil {
		return err
	}

	patch := client.MergeFrom(dataImage.DeepCopy())
	if setBackupLabel(dataImage) {
		if err := r.Patch(ctx, dataImage, patch); err != nil {
			return fmt.Errorf("failed to patch DataImage %s/%s: %w", dataImage.Namespace, dataImage.Name, err)
		}
	}
	return nil
}

// otherHostUser returns which other ImageClusterInstall uses the referenced host, or "" if none
// does. That is the one that created the host's DataImage or, when there is no DataImage (it is
// removed by post-cleanup), the one that recorded the host in its status.
func (r *ImageClusterInstallReconciler) otherHostUser(ctx context.Context, ici *v1alpha1.ImageClusterInstall) (string, error) {
	ref := ici.Spec.BareMetalHostRef
	if ref == nil || ref.Name == "" {
		return "", nil
	}
	dataImage, err := getDataImage(ctx, r.Client, ref.Namespace, ref.Name)
	if err != nil && !k8sapierrors.IsNotFound(err) {
		return "", err
	}
	if err == nil && dataImage.DeletionTimestamp.IsZero() {
		if dataImageOwnedBy(dataImage, ici) {
			return "", nil
		}
		if owner := dataImage.Annotations[dataImageOwnerAnnotation]; owner != "" {
			return "ImageClusterInstall " + owner, nil
		}
		return "another ImageClusterInstall", nil
	}

	if ici.Status.BareMetalHostRef != nil && *ici.Status.BareMetalHostRef == *ref {
		return "", nil
	}
	icis := &v1alpha1.ImageClusterInstallList{}
	if err := r.List(ctx, icis, client.MatchingFields{
		".spec.bareMetalHostRef.name":      ref.Name,
		".spec.bareMetalHostRef.namespace": ref.Namespace,
	}); err != nil {
		return "", fmt.Errorf("failed to list ImageClusterInstalls using BareMetalHost %s/%s: %w", ref.Namespace, ref.Name, err)
	}
	for _, other := range icis.Items {
		if (other.Namespace == ici.Namespace && other.Name == ici.Name) || !other.DeletionTimestamp.IsZero() {
			continue
		}
		if other.Status.BareMetalHostRef != nil && *other.Status.BareMetalHostRef == *ref {
			return "ImageClusterInstall " + other.Namespace + "/" + other.Name, nil
		}
	}
	return "", nil
}

func (r *ImageClusterInstallReconciler) labelReferencedObjectsForBackup(ctx context.Context, log logrus.FieldLogger, ici *v1alpha1.ImageClusterInstall, cd *hivev1.ClusterDeployment) {
	if ici.Spec.CABundleRef != nil {
		caBundleKey := types.NamespacedName{Name: ici.Spec.CABundleRef.Name, Namespace: ici.Namespace}
		if err := r.labelConfigMapForBackup(ctx, caBundleKey); err != nil {
			log.WithError(err).Errorf("failed to label ConfigMap %s for backup", caBundleKey)
		}
	}

	for _, manifestRef := range ici.Spec.ExtraManifestsRefs {
		manifestKey := types.NamespacedName{Name: manifestRef.Name, Namespace: ici.Namespace}
		if err := r.labelConfigMapForBackup(ctx, manifestKey); err != nil {
			log.WithError(err).Errorf("failed to label ConfigMap %s for backup", manifestKey)
		}
	}

	if cd != nil {
		reconfigKey := types.NamespacedName{Name: credentials.SeedReconfigurationSecretName(cd.Name), Namespace: cd.Namespace}
		if err := r.labelSecretForBackup(ctx, reconfigKey); err != nil {
			log.WithError(err).Errorf("failed to label Secret %s for backup", reconfigKey)
		}

		if cd.Spec.PullSecretRef != nil {
			psKey := types.NamespacedName{Name: cd.Spec.PullSecretRef.Name, Namespace: cd.Namespace}
			if err := r.labelSecretForBackup(ctx, psKey); err != nil {
				log.WithError(err).Errorf("failed to label Secret %s for backup", psKey)
			}
		}
	}

	// Don't label a host, or its DataImage, that another ImageClusterInstall uses.
	if otherUser, err := r.otherHostUser(ctx, ici); err != nil {
		log.WithError(err).Error("failed to check whether the referenced host is used by another ImageClusterInstall")
	} else if ici.Spec.BareMetalHostRef != nil && otherUser == "" {
		if err := r.labelBMHForBackup(ctx, ici.Spec.BareMetalHostRef); err != nil {
			log.WithError(err).Errorf("failed to label BMH %s/%s for backup", ici.Spec.BareMetalHostRef.Namespace, ici.Spec.BareMetalHostRef.Name)
		}

		if err := r.labelDataImageForBackup(ctx, ici.Spec.BareMetalHostRef); err != nil {
			log.WithError(err).Errorf("failed to label DataImage %s/%s for backup", ici.Spec.BareMetalHostRef.Namespace, ici.Spec.BareMetalHostRef.Name)
		}
	}

	if ici.Spec.ClusterMetadata != nil {
		kubeconfigKey := types.NamespacedName{Name: ici.Spec.ClusterMetadata.AdminKubeconfigSecretRef.Name, Namespace: ici.Namespace}
		if err := r.labelSecretForBackup(ctx, kubeconfigKey); err != nil {
			log.WithError(err).Errorf("failed to label Secret %s for backup", kubeconfigKey)
		}
		if ici.Spec.ClusterMetadata.AdminPasswordSecretRef != nil {
			passwordKey := types.NamespacedName{Name: ici.Spec.ClusterMetadata.AdminPasswordSecretRef.Name, Namespace: ici.Namespace}
			if err := r.labelSecretForBackup(ctx, passwordKey); err != nil {
				log.WithError(err).Errorf("failed to label Secret %s for backup", passwordKey)
			}
		}
	}
}

func (r *ImageClusterInstallReconciler) configDirs(ici *v1alpha1.ImageClusterInstall) (string, string, error) {
	lockDir := filepath.Join(r.Options.DataDir, "namespaces", ici.Namespace, string(ici.ObjectMeta.UID))
	filesDir := filepath.Join(lockDir, FilesDir)
	if err := os.MkdirAll(filesDir, 0700); err != nil {
		return "", "", fmt.Errorf("failed to create directory %s: %w", filesDir, err)
	}

	return lockDir, filesDir, nil
}

// writeInputData writes files required by openshift installer to create image-based configuration iso
// and then runs installer to create it.
func (r *ImageClusterInstallReconciler) writeInputData(
	ctx context.Context, log logrus.FieldLogger,
	ici *v1alpha1.ImageClusterInstall,
	cd *hivev1.ClusterDeployment,
	bmh *bmh_v1alpha1.BareMetalHost) (ctrl.Result, error) {

	lockDir, filesDir, err := r.configDirs(ici)
	if err != nil {
		return ctrl.Result{}, err
	}

	locked, lockErr, funcErr := filelock.WithWriteLock(lockDir, func() (err error) {

		isoWorkDir := filepath.Join(filesDir, ClusterConfigDir)
		if verifyIsoAndAuthExists(isoWorkDir) {
			// in case image exists we should ensure credentials in case something failed before it
			return r.ensureCreds(ctx, log, cd, isoWorkDir)
		}
		log.Info("writing input data for image cluster install")

		os.RemoveAll(isoWorkDir)
		if err = os.MkdirAll(isoWorkDir, 0700); err != nil {
			return fmt.Errorf("failed to create directory %s: %w", isoWorkDir, err)
		}

		psData, err := r.getValidPullSecret(ctx, cd.Spec.PullSecretRef, cd.Namespace)
		if err != nil {
			return fmt.Errorf("failed to get valid pull secret: %w", err)
		}

		caBundle, err := r.getCABundle(ctx, ici.Spec.CABundleRef, ici.Namespace)
		if err != nil {
			return fmt.Errorf("failed to get ca bundle: %w", err)
		}

		if err = r.generateExtraManifests(ctx, isoWorkDir, ici); err != nil {
			return fmt.Errorf("failed to generate extra manifests: %w", err)
		}

		configFilePath := isoWorkDir
		idData, secretsExist, err := r.Credentials.ClusterIdentitySecrets(ctx, cd)
		if err != nil {
			return fmt.Errorf("failed to check existence of cluster identity secrets: %w", err)
		}
		// if the secrets exist, create the config files in a temp dir to build the initial seed reconfig
		// if they don't, create them in the working dir
		if secretsExist {
			tmpDirPath, err := os.MkdirTemp("", "asset-generation-")
			if err != nil {
				return fmt.Errorf("failed to create tempdir: %w", err)
			}
			defer os.RemoveAll(tmpDirPath)
			configFilePath = tmpDirPath
		}

		log.Info("writing install config")
		if err := installer.WriteInstallConfig(ici, cd, psData, caBundle, filepath.Join(configFilePath, installConfigFilename)); err != nil {
			return fmt.Errorf("failed to write install config: %w", err)
		}

		if err := r.writeImageBaseConfig(ctx, ici, bmh, filepath.Join(configFilePath, imageBasedConfigFilename)); err != nil {
			return fmt.Errorf("failed to write install config: %w", err)
		}

		if secretsExist {
			if err := r.Installer.WriteReinstallData(ctx, configFilePath, isoWorkDir, idData); err != nil {
				return fmt.Errorf("failed to write reinstall data: %w", err)
			}
		}

		if err := r.Installer.CreateInstallationIso(ctx, log, isoWorkDir); err != nil {
			return fmt.Errorf("failed to create installation iso: %w", err)
		}

		return r.ensureCreds(ctx, log, cd, isoWorkDir)

	})
	if lockErr != nil {
		return ctrl.Result{}, fmt.Errorf("failed to acquire file lock: %w", lockErr)
	}
	if funcErr != nil {
		return ctrl.Result{}, fmt.Errorf("failed to write input data: %w", funcErr)
	}
	if !locked {
		log.Info("requeueing due to lock contention")
		return ctrl.Result{RequeueAfter: time.Second * 5}, nil
	}

	return ctrl.Result{}, nil
}

func (r *ImageClusterInstallReconciler) generateExtraManifests(
	ctx context.Context,
	clusterConfigPath string,
	ici *v1alpha1.ImageClusterInstall) error {

	extraManifestsPath := filepath.Join(clusterConfigPath, extraManifestsDir)
	if err := os.MkdirAll(extraManifestsPath, 0700); err != nil {
		return fmt.Errorf("failed to create directory %s: %w", extraManifestsPath, err)
	}

	if err := r.writeInvokerCM(filepath.Join(extraManifestsPath, invokerCMFileName)); err != nil {
		return fmt.Errorf("failed to write invoker config map: %w", err)
	}
	if err := r.writeIBIOStartTimeCM(filepath.Join(extraManifestsPath, monitor.IBIOStartTimeCM+".yaml")); err != nil {
		return fmt.Errorf("failed to write %s config map: %w", monitor.IBIOStartTimeCM, err)
	}

	if ici.Spec.ExtraManifestsRefs != nil {
		for _, cmRef := range ici.Spec.ExtraManifestsRefs {
			cm := &corev1.ConfigMap{}
			key := types.NamespacedName{Name: cmRef.Name, Namespace: ici.Namespace}
			if err := r.Get(ctx, key, cm); err != nil {
				return fmt.Errorf("failed to get extraManifests config map %w", err)
			}

			for name, content := range cm.Data {
				var y any
				if err := yaml.Unmarshal([]byte(content), &y); err != nil {
					return fmt.Errorf("failed to validate manifest file %s: %w", name, err)
				}
				if err := os.WriteFile(filepath.Join(extraManifestsPath, name), []byte(content), 0644); err != nil {
					return fmt.Errorf("failed to write extra manifest file: %w", err)
				}
			}
		}
	}
	return nil
}

func (r *ImageClusterInstallReconciler) ensureCreds(ctx context.Context, log logrus.FieldLogger, cd *hivev1.ClusterDeployment, workDir string) error {
	if err := r.Credentials.EnsureAdminPasswordSecret(ctx, log, cd, filepath.Join(workDir, authDir, kubeAdminFile)); err != nil {
		return fmt.Errorf("failed to ensure admin password secret: %w", err)
	}

	if err := r.Credentials.EnsureKubeconfigSecret(ctx, log, cd, filepath.Join(workDir, authDir, credentials.Kubeconfig)); err != nil {
		return fmt.Errorf("failed to ensure kubeconfig secret: %w", err)
	}

	if err := r.Credentials.EnsureSeedReconfigurationSecret(ctx, log, cd, filepath.Join(workDir, ClusterConfigDir, credentials.SeedReconfigurationFileName)); err != nil {
		return fmt.Errorf("failed to ensure seed reconfiguration secret %w", err)
	}

	return nil
}

func (r *ImageClusterInstallReconciler) imageSetRegistry(ctx context.Context, ici *v1alpha1.ImageClusterInstall) (string, error) {
	cis := hivev1.ClusterImageSet{}
	key := types.NamespacedName{Name: ici.Spec.ImageSetRef.Name, Namespace: ici.Namespace}
	if err := r.Get(ctx, key, &cis); err != nil {
		return "", fmt.Errorf("failed to get ClusterImageSet %s: %w", key, err)
	}
	releaseImage := cis.Spec.ReleaseImage

	ref, err := reference.Parse(releaseImage)
	if err != nil {
		return "", fmt.Errorf("failed to parse ReleaseImage from ClusterImageSet: %w", err)
	}

	namedRef, ok := ref.(reference.Named)
	if !ok {
		return "", fmt.Errorf("failed to parse registry name from image %s", ref)
	}

	return strings.Split(namedRef.Name(), "/")[0], nil
}

// nmstateConfig in case bmh was configured with static networking we want to use this configuration
func (r *ImageClusterInstallReconciler) nmstateConfig(
	ctx context.Context,
	bmh *bmh_v1alpha1.BareMetalHost) (string, error) {
	if bmh == nil || bmh.Spec.PreprovisioningNetworkDataName == "" {
		return "", nil
	}

	nmstateConfigSecret := &corev1.Secret{}
	key := types.NamespacedName{Name: bmh.Spec.PreprovisioningNetworkDataName, Namespace: bmh.Namespace}
	if err := r.NoncachedClient.Get(ctx, key, nmstateConfigSecret); err != nil {
		return "", fmt.Errorf("failed to get network config secret %s: %w", key, err)
	}

	nmstate, present := nmstateConfigSecret.Data[nmstateSecretKey]
	if !present {
		return "", fmt.Errorf("referenced networking secret %s does not contain the required key %s", key, nmstateSecretKey)
	}

	var nmstateData map[string]any
	if err := yaml.Unmarshal(nmstate, &nmstateData); err != nil {
		return "", fmt.Errorf("failed to unmarshal nmstate data: %w", err)
	}

	return string(nmstate), nil
}

func (r *ImageClusterInstallReconciler) writeImageBaseConfig(ctx context.Context,
	ici *v1alpha1.ImageClusterInstall,
	bmh *bmh_v1alpha1.BareMetalHost,
	file string) error {
	nmstate, err := r.nmstateConfig(ctx, bmh)
	if err != nil {
		return err
	}
	releaseRegistry, err := r.imageSetRegistry(ctx, ici)
	if err != nil {
		return err
	}
	if err := installer.WriteImageBaseConfig(ctx, ici, releaseRegistry, nmstate, file); err != nil {
		return fmt.Errorf("failed to generate %s: %w", file, err)
	}
	return nil
}

func (r *ImageClusterInstallReconciler) getCABundle(ctx context.Context, ref *corev1.LocalObjectReference, ns string) (string, error) {
	if ref == nil {
		return "", nil
	}

	cm := &corev1.ConfigMap{}
	key := types.NamespacedName{Name: ref.Name, Namespace: ns}
	if err := r.Get(ctx, key, cm); err != nil {
		return "", fmt.Errorf("failed to get CABundle config map: %w", err)
	}

	data, ok := cm.Data[caBundleFileName]
	if !ok {
		return "", fmt.Errorf("%s key missing from CABundle config map", caBundleFileName)
	}

	return data, nil
}

func (r *ImageClusterInstallReconciler) setClusterInstallMetadata(
	ctx context.Context,
	log logrus.FieldLogger,
	ici *v1alpha1.ImageClusterInstall,
	cd *hivev1.ClusterDeployment) error {

	// current state of cluster metadata is the source of truth for IDs if they are set
	kubeconfigSecret := credentials.KubeconfigSecretName(cd.Name)
	kubeadminPasswordSecret := credentials.KubeadminPasswordSecretName(cd.Name)
	if ici.Spec.ClusterMetadata != nil &&
		ici.Spec.ClusterMetadata.ClusterID != "" &&
		ici.Spec.ClusterMetadata.InfraID != "" &&
		ici.Spec.ClusterMetadata.AdminKubeconfigSecretRef.Name == kubeconfigSecret &&
		ici.Spec.ClusterMetadata.AdminPasswordSecretRef.Name == kubeadminPasswordSecret {
		return nil
	}

	// do this here rather than in the secret import because these values are needed as input to the image based config file
	secretClusterID, secretInfraID, err := r.Credentials.SeedReconfigSecretClusterIDs(ctx, log, cd)
	if err != nil {
		return fmt.Errorf("failed to get seed reconfiguration secret: %w", err)
	}

	var clusterID string
	switch {
	case ici.Spec.ClusterMetadata != nil && ici.Spec.ClusterMetadata.ClusterID != "":
		clusterID = ici.Spec.ClusterMetadata.ClusterID
	case secretClusterID != "":
		clusterID = secretClusterID
		log.Infof("using cluster ID (%s) from seed reconfiguration secret", clusterID)
	default:
		clusterID = uuid.New().String()
		log.Infof("created new cluster ID %s", clusterID)
	}

	var infraID string
	switch {
	case ici.Spec.ClusterMetadata != nil && ici.Spec.ClusterMetadata.InfraID != "":
		infraID = ici.Spec.ClusterMetadata.InfraID
	case secretInfraID != "":
		infraID = secretInfraID
		log.Infof("using infra ID (%s) from seed reconfiguration secret", infraID)
	default:
		infraID = generateInfraID(cd.Spec.ClusterName)
		log.Infof("created new infra ID %s", infraID)
	}

	patch := client.MergeFrom(ici.DeepCopy())
	ici.Spec.ClusterMetadata = &hivev1.ClusterMetadata{
		ClusterID: clusterID,
		InfraID:   infraID,
		AdminKubeconfigSecretRef: corev1.LocalObjectReference{
			Name: kubeconfigSecret,
		},
		AdminPasswordSecretRef: &corev1.LocalObjectReference{
			Name: kubeadminPasswordSecret,
		},
	}

	if err := r.Patch(ctx, ici, patch); err != nil {
		return fmt.Errorf("failed to patch ImageClusterInstall %s/%s: %w", ici.Namespace, ici.Name, err)
	}
	return nil
}

// Implementation from openshift-installer here: https://github.com/openshift/installer/blob/67c114a4b82ed509dc292fa81d63030c8b4118ee/pkg/asset/installconfig/clusterid.go#L60-L79
func generateInfraID(base string) string {
	// replace all characters that are not `alphanum` or `-` with `-`
	re := regexp.MustCompile("[^A-Za-z0-9-]")
	base = re.ReplaceAllString(base, "-")

	// replace all multiple dashes in a sequence with single one.
	re = regexp.MustCompile(`-{2,}`)
	base = re.ReplaceAllString(base, "-")

	maxBaseLen := 21
	// truncate to maxBaseLen
	if len(base) > maxBaseLen {
		base = base[:maxBaseLen]
	}
	base = strings.TrimRight(base, "-")

	// add random chars to the end to randomize
	return fmt.Sprintf("%s-%s", base, utilrand.String(5))
}

// getValidPullSecret validates the pull secret reference and format, return the pull secret data
func (r *ImageClusterInstallReconciler) getValidPullSecret(ctx context.Context, psRef *corev1.LocalObjectReference, namespace string) (string, error) {
	if psRef == nil || psRef.Name == "" || namespace == "" {
		return "", errors.New("missing reference to pull secret")
	}
	key := types.NamespacedName{Name: psRef.Name, Namespace: namespace}
	s := &corev1.Secret{}
	if err := r.NoncachedClient.Get(ctx, key, s); err != nil {
		return "", fmt.Errorf("failed to find secret %s: %w", key.Name, err)
	}
	psData, ok := s.Data[corev1.DockerConfigJsonKey]
	if !ok {
		return "", fmt.Errorf("secret %s did not contain key %s", key.Name, corev1.DockerConfigJsonKey)
	}

	err := r.validatePullSecret(string(psData))
	if err != nil {
		return "", fmt.Errorf("invalid pull secret data in secret %w", err)
	}
	return string(psData), nil
}

// validatePullSecret checks if the given string is a valid image pull secret and returns an error if not.
func (r *ImageClusterInstallReconciler) validatePullSecret(pullSecret string) error {
	var s imagePullSecret

	err := json.Unmarshal([]byte(strings.TrimSpace(pullSecret)), &s)
	if err != nil {
		return fmt.Errorf("pull secret must be a well-formed JSON: %w", err)
	}

	if len(s.Auths) == 0 {
		return errors.New("pull secret must contain 'auths' JSON-object field")
	}
	errs := []error{}

	for d, a := range s.Auths {
		auth, authPresent := a["auth"]
		if !authPresent {
			errs = append(errs, fmt.Errorf("invalid pull secret: %q JSON-object requires 'auth' field", d))
			continue
		}
		authStr, ok := auth.(string)
		if !ok {
			errs = append(errs, fmt.Errorf("invalid pull secret: 'auth' field of %q is not a string", d))
			continue
		}
		data, err := base64.StdEncoding.DecodeString(authStr)
		if err != nil {
			errs = append(errs, fmt.Errorf("invalid pull secret: 'auth' fields of %q are not base64-encoded", d))
			continue
		}
		res := bytes.Split(data, []byte(":"))
		if len(res) != 2 {
			errs = append(errs, fmt.Errorf("invalid pull secret: 'auth' for %s is not in 'user:password' format", d))
		}
	}
	return k8serrors.NewAggregate(errs)
}

func (r *ImageClusterInstallReconciler) handleFinalizer(ctx context.Context, log logrus.FieldLogger, ici *v1alpha1.ImageClusterInstall) (ctrl.Result, bool, error) {
	if ici.DeletionTimestamp.IsZero() {
		patch := client.MergeFrom(ici.DeepCopy())
		if controllerutil.AddFinalizer(ici, clusterInstallFinalizerName) {
			// update and requeue if the finalizer was added
			if err := r.Patch(ctx, ici, patch); err != nil {
				return ctrl.Result{Requeue: true}, true, fmt.Errorf("failed to add the finalizer: %w", err)
			}
			return ctrl.Result{Requeue: true}, true, nil
		}
		return ctrl.Result{}, false, nil
	}

	removeFinalizer := func() error {
		log.Info("removing image cluster install finalizer")
		patch := client.MergeFrom(ici.DeepCopy())
		if controllerutil.RemoveFinalizer(ici, clusterInstallFinalizerName) {
			if err := r.Patch(ctx, ici, patch); err != nil {
				return fmt.Errorf("failed to remove the finalizer: %w", err)
			}
		}
		return nil
	}

	lockDir, _, err := r.configDirs(ici)
	if err != nil {
		return ctrl.Result{}, true, err
	}

	if _, err := os.Stat(lockDir); err == nil {
		locked, lockErr, funcErr := filelock.WithWriteLock(lockDir, func() error {
			log.Info("removing files for image cluster install")
			return os.RemoveAll(lockDir)
		})
		if lockErr != nil {
			return ctrl.Result{}, true, fmt.Errorf("failed to acquire file lock: %w", lockErr)
		}
		if funcErr != nil {
			return ctrl.Result{}, true, fmt.Errorf("failed to remove %s: %w", lockDir, funcErr)
		}
		if !locked {
			log.Info("requeueing due to lock contention")
			return ctrl.Result{RequeueAfter: time.Second * 5}, true, nil
		}
	} else if !os.IsNotExist(err) {
		return ctrl.Result{}, true, fmt.Errorf("failed to stat config directory %s: %w", lockDir, err)
	}

	if ici.Spec.BareMetalHostRef != nil {
		key := types.NamespacedName{
			Name:      ici.Spec.BareMetalHostRef.Name,
			Namespace: ici.Spec.BareMetalHostRef.Namespace,
		}

		dataImage, err := removeBMHDataImage(ctx, r.Client, log, ici, key)
		if err != nil {
			return ctrl.Result{}, true, fmt.Errorf("failed to delete DataImage %s/%s: %w", key.Namespace, key.Name, err)
		}
		if dataImage != nil {
			log.Infof("Waiting for DataImage %s/%s to get deleted", key.Namespace, key.Name)
			return ctrl.Result{RequeueAfter: 1 * time.Minute}, true, nil
		}
	}
	return ctrl.Result{}, true, removeFinalizer()
}

func (r *ImageClusterInstallReconciler) writeInvokerCM(filePath string) error {
	cm := &corev1.ConfigMap{
		TypeMeta: metav1.TypeMeta{
			APIVersion: corev1.SchemeGroupVersion.String(),
			Kind:       "ConfigMap",
		},
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "openshift-config",
			Name:      "openshift-install-manifests",
		},
		Data: map[string]string{
			"invoker": imageBasedInstallInvoker,
		},
	}
	data, err := json.Marshal(cm)
	if err != nil {
		return fmt.Errorf("failed to marshal openshift-install-manifests: %w", err)
	}
	if err := os.WriteFile(filePath, data, 0644); err != nil {
		return fmt.Errorf("failed to write file: %w", err)
	}
	return nil
}

func (r *ImageClusterInstallReconciler) writeIBIOStartTimeCM(filePath string) error {
	cm := &corev1.ConfigMap{
		TypeMeta: metav1.TypeMeta{
			APIVersion: corev1.SchemeGroupVersion.String(),
			Kind:       "ConfigMap",
		},
		ObjectMeta: metav1.ObjectMeta{
			Namespace: monitor.OcpConfigNamespace,
			Name:      monitor.IBIOStartTimeCM,
		},
	}
	data, err := json.Marshal(cm)
	if err != nil {
		return fmt.Errorf("failed to marshal %s: %w", monitor.IBIOStartTimeCM, err)
	}

	if err := os.WriteFile(filePath, data, 0644); err != nil {
		return fmt.Errorf("failed to write file: %w", err)
	}
	return nil
}

func ipInCidr(ipAddr, cidr string) (bool, error) {
	_, ipNet, err := net.ParseCIDR(cidr)
	if err != nil {
		return false, fmt.Errorf("failed to parse CIDR %q: %w", cidr, err)
	}
	ip := net.ParseIP(ipAddr)
	if ip == nil {
		return false, errors.New("ip is nil")
	}
	return ipNet.Contains(ip), nil
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func verifyIsoAndAuthExists(clusterConfigPath string) bool {
	for _, file := range []string{filepath.Join(clusterConfigPath, IsoName),
		filepath.Join(clusterConfigPath, authDir, kubeAdminFile),
		filepath.Join(clusterConfigPath, authDir, credentials.Kubeconfig),
		filepath.Join(clusterConfigPath, ClusterConfigDir, credentials.SeedReconfigurationFileName)} {
		if !fileExists(file) {
			return false
		}
	}

	return true
}

// iciIsBeingRestored returns true if the status is completely empty and the velero restore source label is present
func iciIsBeingRestored(ici *v1alpha1.ImageClusterInstall) bool {
	_, hasLabel := ici.ObjectMeta.Labels[restoreSourceLabel]
	return hasLabel &&
		len(ici.Status.Conditions) == 0 &&
		ici.Status.InstallRestarts == 0 &&
		ici.Status.BareMetalHostRef == nil &&
		ici.Status.BootTime.IsZero()
}

func (r *ImageClusterInstallReconciler) ensureRestoreStatusAnnotation(ctx context.Context, ici *v1alpha1.ImageClusterInstall) error {
	patch := client.MergeFrom(ici.DeepCopy())
	if !setAnnotationIfNotExists(&ici.ObjectMeta, restoreStatusAnnotation, restoreStatusAnnotationValue) {
		return nil
	}
	if err := r.Patch(ctx, ici, patch); err != nil {
		return fmt.Errorf("failed to patch annotations of ImageClusterInstall %s/%s: %w", ici.Namespace, ici.Name, err)
	}
	return nil
}

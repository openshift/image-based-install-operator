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
	"context"
	"fmt"
	"net/url"
	"path"
	"strings"
	"time"

	k8sapierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	bmh_v1alpha1 "github.com/metal3-io/baremetal-operator/apis/metal3.io/v1alpha1"
	"github.com/sirupsen/logrus"

	"github.com/openshift/image-based-install-operator/api/v1alpha1"
)

func getDataImage(ctx context.Context, c client.Client, namespace, name string) (*bmh_v1alpha1.DataImage, error) {
	dataImage := &bmh_v1alpha1.DataImage{}
	key := types.NamespacedName{Name: name, Namespace: namespace}
	if err := c.Get(ctx, key, dataImage); err != nil {
		return nil, fmt.Errorf("failed to get DataImage %s/%s: %w", namespace, name, err)
	}
	return dataImage, nil
}

// dataImageOwnedBy reports whether ici created the DataImage. DataImages created before the
// owner annotation existed count as ici's when ici recorded the host as its own or the image
// URL is ici's.
func dataImageOwnedBy(dataImage *bmh_v1alpha1.DataImage, ici *v1alpha1.ImageClusterInstall) bool {
	if owner, ok := dataImage.Annotations[dataImageOwnerAnnotation]; ok {
		return owner == ici.Namespace+"/"+ici.Name
	}
	if ref := ici.Status.BareMetalHostRef; ref != nil && ref.Name == dataImage.Name && ref.Namespace == dataImage.Namespace {
		return true
	}
	u, err := url.Parse(dataImage.Spec.URL)
	if err != nil || ici.UID == "" {
		return false
	}
	prefix := path.Join("/images", ici.Namespace, string(ici.UID))
	return strings.HasSuffix(u.Path, prefix+".iso") || strings.Contains(u.Path, prefix+"/")
}

// deleteDataImage deletes the DataImage if ici created it. It returns nil when there is
// nothing for ici to delete.
func deleteDataImage(ctx context.Context, c client.Client, log logrus.FieldLogger, ici *v1alpha1.ImageClusterInstall, dataImageRef types.NamespacedName) (*bmh_v1alpha1.DataImage, error) {
	dataImage := &bmh_v1alpha1.DataImage{}
	if err := c.Get(ctx, dataImageRef, dataImage); err != nil {
		if k8sapierrors.IsNotFound(err) {
			log.Infof("Can't find DataImage from BareMetalHost %s/%s, Nothing to remove", dataImageRef.Namespace, dataImageRef.Name)
			return nil, nil
		}
		return nil, fmt.Errorf("failed to get DataImage %s/%s: %w", dataImageRef.Namespace, dataImageRef.Name, err)
	}
	if !dataImageOwnedBy(dataImage, ici) {
		log.Warnf("DataImage %s/%s was not created by this ImageClusterInstall, leaving it and its host alone", dataImageRef.Namespace, dataImageRef.Name)
		return nil, nil
	}

	log.Infof("Deleting DataImage %s/%s, deletion may take some time since a BMH restart is required", dataImageRef.Namespace, dataImageRef.Name)
	// Delete only the DataImage checked above, not one that replaced it since.
	if err := c.Delete(ctx, dataImage, client.Preconditions{UID: &dataImage.UID}); err != nil {
		return dataImage, fmt.Errorf("delete request failed: %w", err)
	}
	return dataImage, nil
}

func removeBMHDataImage(ctx context.Context, c client.Client, log logrus.FieldLogger, ici *v1alpha1.ImageClusterInstall, bmhRef types.NamespacedName) (*bmh_v1alpha1.DataImage, error) {
	dataImage, err := deleteDataImage(ctx, c, log, ici, bmhRef)
	if err != nil || dataImage == nil {
		return dataImage, err
	}

	bmh := &bmh_v1alpha1.BareMetalHost{}
	if err := c.Get(ctx, bmhRef, bmh); err != nil {
		if k8sapierrors.IsNotFound(err) {
			log.Warnf("Referenced BareMetalHost %s/%s does not exist, not waiting for dataImage deletion", bmhRef.Namespace, bmhRef.Name)
			return nil, nil
		}
		return dataImage, fmt.Errorf("failed to get BareMetalHost %s/%s: %w", bmhRef.Namespace, bmhRef.Name, err)
	}
	return dataImage, attachAndRebootBMH(ctx, c, log, bmh)
}

func attachAndRebootBMH(ctx context.Context, c client.Client, log logrus.FieldLogger, bmh *bmh_v1alpha1.BareMetalHost) error {
	patch := client.MergeFrom(bmh.DeepCopy())
	dirty := false
	if annotationExists(&bmh.ObjectMeta, detachedAnnotation) {
		log.Infof("Removing Detached annotation if exists on BareMetalHost %s/%s", bmh.Namespace, bmh.Name)
		delete(bmh.ObjectMeta.Annotations, detachedAnnotation)
		dirty = true
	}
	if setAnnotationIfNotExists(&bmh.ObjectMeta, rebootAnnotation, rebootAnnotationValue) {
		log.Infof("Adding reboot annotation to BareMetalHost %s/%s", bmh.Namespace, bmh.Name)
		dirty = true
	}
	if dirty {
		if err := c.Patch(ctx, bmh, patch); err != nil {
			return fmt.Errorf("failed to patch annotations of BareMetalHost %s/%s: %w", bmh.Namespace, bmh.Name, err)
		}
	}
	return nil
}

func getBMH(ctx context.Context, c client.Client, bmhRef *v1alpha1.BareMetalHostReference) (*bmh_v1alpha1.BareMetalHost, error) {
	bmh := &bmh_v1alpha1.BareMetalHost{}
	key := types.NamespacedName{
		Name:      bmhRef.Name,
		Namespace: bmhRef.Namespace,
	}
	if err := c.Get(ctx, key, bmh); err != nil {
		return nil, fmt.Errorf("failed to get BareMetalHost %s/%s: %w", bmhRef.Namespace, bmhRef.Name, err)
	}

	return bmh, nil
}

func setAnnotationIfNotExists(meta *metav1.ObjectMeta, key string, value string) bool {
	if meta.Annotations == nil {
		meta.Annotations = make(map[string]string)
	}
	if _, ok := meta.Annotations[key]; !ok {
		meta.Annotations[key] = value
		return true
	}
	return false
}

func annotationExists(meta *metav1.ObjectMeta, key string) bool {
	if meta.Annotations == nil {
		return false
	}
	_, ok := meta.Annotations[key]
	return ok
}

func isPostCleanupEnabled(ici *v1alpha1.ImageClusterInstall) bool {
	if ici.Annotations == nil {
		return false
	}
	return ici.Annotations[postCleanupAnnotation] == postCleanupAnnotationValue
}

// handlePostCleanup deletes the DataImage for completed ICIs that have the post-cleanup annotation set to "true".
// This is the only code path that removes the DataImage after install completion.
func handlePostCleanup(ctx context.Context, c client.Client, log logrus.FieldLogger, ici *v1alpha1.ImageClusterInstall) (ctrl.Result, error) {
	if !isPostCleanupEnabled(ici) {
		return ctrl.Result{}, nil
	}
	if ici.Spec.BareMetalHostRef == nil {
		return ctrl.Result{}, nil
	}

	bmhRef := types.NamespacedName{
		Name:      ici.Spec.BareMetalHostRef.Name,
		Namespace: ici.Spec.BareMetalHostRef.Namespace,
	}
	if _, err := removeBMHDataImage(ctx, c, log, ici, bmhRef); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to delete DataImage %s/%s: %w", bmhRef.Namespace, bmhRef.Name, err)
	}

	// removeBMHDataImage returns the deleted object even when the API has already removed it,
	// so re-check whether the DataImage still exists (e.g. finalizer pending).
	dataImage, err := getDataImage(ctx, c, bmhRef.Namespace, bmhRef.Name)
	if err != nil && !k8sapierrors.IsNotFound(err) {
		return ctrl.Result{}, err
	}
	if dataImage != nil && dataImageOwnedBy(dataImage, ici) {
		log.Infof("Waiting for DataImage %s/%s to be deleted after install completion", bmhRef.Namespace, bmhRef.Name)
		return ctrl.Result{RequeueAfter: time.Minute}, nil
	}
	return ctrl.Result{}, nil
}

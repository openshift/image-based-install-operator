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

// Package v1alpha1 holds the admission webhook for the v1alpha1 ImageClusterInstall. It is kept
// out of the API package so the API types do not depend on a client.
package v1alpha1

import (
	"context"
	"fmt"
	"reflect"

	authorizationv1 "k8s.io/api/authorization/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	apiv1alpha1 "github.com/openshift/image-based-install-operator/api/v1alpha1"
)

//+kubebuilder:rbac:groups=authorization.k8s.io,resources=subjectaccessreviews,verbs=create

// SetupImageClusterInstallWebhookWithManager registers the ImageClusterInstall validating webhook.
func SetupImageClusterInstallWebhookWithManager(mgr ctrl.Manager) error {
	if err := ctrl.NewWebhookManagedBy(mgr).
		For(&apiv1alpha1.ImageClusterInstall{}).
		WithValidator(&ImageClusterInstallValidator{Client: mgr.GetClient()}).
		Complete(); err != nil {
		return fmt.Errorf("failed to set up the ImageClusterInstall webhook: %w", err)
	}
	return nil
}

// ImageClusterInstallValidator runs the spec validation and checks that the requesting user
// may update the referenced BareMetalHost. The controller acts on that host with its own
// service account, and the host may be in another namespace, so admission is the only place
// where the requester is known.
type ImageClusterInstallValidator struct {
	Client client.Client
}

var _ admission.CustomValidator = &ImageClusterInstallValidator{}

func (v *ImageClusterInstallValidator) ValidateCreate(ctx context.Context, obj runtime.Object) (admission.Warnings, error) {
	ici, ok := obj.(*apiv1alpha1.ImageClusterInstall)
	if !ok {
		return nil, fmt.Errorf("expected an ImageClusterInstall but got %T", obj)
	}
	if warnings, err := ici.ValidateCreate(); err != nil {
		return warnings, err
	}
	return nil, v.authorizeBareMetalHostRef(ctx, ici.Spec.BareMetalHostRef)
}

func (v *ImageClusterInstallValidator) ValidateUpdate(ctx context.Context, oldObj, newObj runtime.Object) (admission.Warnings, error) {
	oldICI, ok := oldObj.(*apiv1alpha1.ImageClusterInstall)
	if !ok {
		return nil, fmt.Errorf("expected an ImageClusterInstall but got %T", oldObj)
	}
	newICI, ok := newObj.(*apiv1alpha1.ImageClusterInstall)
	if !ok {
		return nil, fmt.Errorf("expected an ImageClusterInstall but got %T", newObj)
	}
	if warnings, err := newICI.ValidateUpdate(oldICI); err != nil {
		return warnings, err
	}
	// Any spec change (SSH key, manifests, ...) ends up on the host, so check the host
	// again, not only when the reference changes.
	if reflect.DeepEqual(oldICI.Spec, newICI.Spec) {
		return nil, nil
	}
	return nil, v.authorizeBareMetalHostRef(ctx, newICI.Spec.BareMetalHostRef)
}

// ValidateDelete is only here because admission.CustomValidator requires it. The webhook
// is not registered for DELETE, so it is never called.
func (v *ImageClusterInstallValidator) ValidateDelete(_ context.Context, _ runtime.Object) (admission.Warnings, error) {
	return nil, nil
}

// authorizeBareMetalHostRef denies the request unless its user may update the referenced
// BareMetalHost. Any error while checking also denies it.
func (v *ImageClusterInstallValidator) authorizeBareMetalHostRef(ctx context.Context, ref *apiv1alpha1.BareMetalHostReference) error {
	if ref == nil || ref.Name == "" {
		return nil
	}
	req, err := admission.RequestFromContext(ctx)
	if err != nil {
		return fmt.Errorf("cannot check access to BareMetalHost %s/%s: %w", ref.Namespace, ref.Name, err)
	}
	extra := make(map[string]authorizationv1.ExtraValue, len(req.UserInfo.Extra))
	for k, val := range req.UserInfo.Extra {
		extra[k] = authorizationv1.ExtraValue(val)
	}
	sar := &authorizationv1.SubjectAccessReview{
		Spec: authorizationv1.SubjectAccessReviewSpec{
			User:   req.UserInfo.Username,
			UID:    req.UserInfo.UID,
			Groups: req.UserInfo.Groups,
			Extra:  extra,
			ResourceAttributes: &authorizationv1.ResourceAttributes{
				Namespace: ref.Namespace,
				Verb:      "update",
				Group:     "metal3.io",
				Resource:  "baremetalhosts",
				Name:      ref.Name,
			},
		},
	}
	if err := v.Client.Create(ctx, sar); err != nil {
		return fmt.Errorf("cannot check access to BareMetalHost %s/%s: %w", ref.Namespace, ref.Name, err)
	}
	if !sar.Status.Allowed {
		return fmt.Errorf("user %q cannot update BareMetalHost %s/%s: an ImageClusterInstall can only reference a BareMetalHost that the requesting user is allowed to update",
			req.UserInfo.Username, ref.Namespace, ref.Name)
	}
	return nil
}

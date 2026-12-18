package v1alpha1

import (
	"context"
	"errors"
	"fmt"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	admissionv1 "k8s.io/api/admission/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	apiv1alpha1 "github.com/openshift/image-based-install-operator/api/v1alpha1"
)

var _ = Describe("ImageClusterInstallValidator BareMetalHost authorization", func() {
	var (
		reviews   []*authorizationv1.SubjectAccessReview
		allowed   bool
		reviewErr error
		validator *ImageClusterInstallValidator
	)

	requestCtx := func() context.Context {
		return admission.NewContextWithRequest(context.Background(), admission.Request{
			AdmissionRequest: admissionv1.AdmissionRequest{UserInfo: authenticationv1.UserInfo{
				Username: "alice",
				UID:      "alice-uid",
				Groups:   []string{"tenant-admins"},
				Extra:    map[string]authenticationv1.ExtraValue{"scopes": {"user:full"}},
			}},
		})
	}

	newICI := func(hostNamespace string) *apiv1alpha1.ImageClusterInstall {
		return &apiv1alpha1.ImageClusterInstall{
			ObjectMeta: metav1.ObjectMeta{Name: "ici", Namespace: "tenant"},
			Spec: apiv1alpha1.ImageClusterInstallSpec{
				Hostname:         "test",
				BareMetalHostRef: &apiv1alpha1.BareMetalHostReference{Name: "host", Namespace: hostNamespace},
			},
		}
	}

	BeforeEach(func() {
		reviews = nil
		allowed = true
		reviewErr = nil
		c := fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
			Create: func(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.CreateOption) error {
				sar, ok := obj.(*authorizationv1.SubjectAccessReview)
				if !ok {
					return fmt.Errorf("unexpected object %T", obj)
				}
				reviews = append(reviews, sar.DeepCopy())
				if reviewErr != nil {
					return reviewErr
				}
				sar.Status.Allowed = allowed
				return nil
			},
		}).Build()
		validator = &ImageClusterInstallValidator{Client: c}
	})

	It("asks whether the requesting user may update the referenced host", func() {
		_, err := validator.ValidateCreate(requestCtx(), newICI("other"))
		Expect(err).NotTo(HaveOccurred())
		Expect(reviews).To(HaveLen(1))
		Expect(reviews[0].Spec.User).To(Equal("alice"))
		Expect(reviews[0].Spec.UID).To(Equal("alice-uid"))
		Expect(reviews[0].Spec.Groups).To(Equal([]string{"tenant-admins"}))
		Expect(reviews[0].Spec.Extra).To(Equal(map[string]authorizationv1.ExtraValue{"scopes": {"user:full"}}))
		Expect(reviews[0].Spec.ResourceAttributes).To(Equal(&authorizationv1.ResourceAttributes{
			Namespace: "other",
			Name:      "host",
			Verb:      "update",
			Group:     "metal3.io",
			Resource:  "baremetalhosts",
		}))
	})

	It("denies a host the user may not update", func() {
		allowed = false
		_, err := validator.ValidateCreate(requestCtx(), newICI("other"))
		Expect(err).To(MatchError(ContainSubstring(`user "alice" cannot update BareMetalHost other/host`)))
	})

	It("denies the request when the access check fails", func() {
		reviewErr = errors.New("apiserver unavailable")
		_, err := validator.ValidateCreate(requestCtx(), newICI("other"))
		Expect(err).To(MatchError(ContainSubstring("apiserver unavailable")))
	})

	It("rejects an invalid spec without checking the host", func() {
		invalid := newICI("tenant")
		invalid.Spec.SSHKey = "not a key"
		_, err := validator.ValidateCreate(requestCtx(), invalid)
		Expect(err).To(MatchError(ContainSubstring("invalid ssh key")))
		_, err = validator.ValidateUpdate(requestCtx(), newICI("tenant"), invalid)
		Expect(err).To(MatchError(ContainSubstring("invalid ssh key")))
		Expect(reviews).To(BeEmpty())
	})

	It("rejects a spec change after the installation started", func() {
		oldICI := newICI("tenant")
		oldICI.Status.BareMetalHostRef = oldICI.Spec.BareMetalHostRef.DeepCopy()
		changed := oldICI.DeepCopy()
		changed.Spec.Hostname = "changed"
		_, err := validator.ValidateUpdate(requestCtx(), oldICI, changed)
		Expect(err).To(MatchError(ContainSubstring("cannot update ImageClusterInstall")))
		Expect(reviews).To(BeEmpty())
	})

	It("checks the host again when an update changes the spec", func() {
		oldICI := newICI("tenant")
		_, err := validator.ValidateUpdate(requestCtx(), oldICI, oldICI.DeepCopy())
		Expect(err).NotTo(HaveOccurred())
		Expect(reviews).To(BeEmpty())

		allowed = false
		_, err = validator.ValidateUpdate(requestCtx(), oldICI, newICI("other"))
		Expect(err).To(MatchError(ContainSubstring("cannot update BareMetalHost other/host")))

		sameHost := oldICI.DeepCopy()
		sameHost.Spec.Hostname = "changed"
		_, err = validator.ValidateUpdate(requestCtx(), oldICI, sameHost)
		Expect(err).To(MatchError(ContainSubstring("cannot update BareMetalHost tenant/host")))
		Expect(reviews).To(HaveLen(2))
	})
})

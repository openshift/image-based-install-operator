package controllers

import (
	"context"
	"os"

	"github.com/google/uuid"
	bmh_v1alpha1 "github.com/metal3-io/baremetal-operator/apis/metal3.io/v1alpha1"
	hivev1 "github.com/openshift/hive/apis/hive/v1"
	"github.com/sirupsen/logrus"
	corev1 "k8s.io/api/core/v1"
	k8sapierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	fakeclient "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/openshift/image-based-install-operator/api/v1alpha1"
)

// withHostRefIndexes adds the indexes SetupWithManager creates to a fake client.
func withHostRefIndexes(b *fakeclient.ClientBuilder) *fakeclient.ClientBuilder {
	index := func(field func(*v1alpha1.BareMetalHostReference) string) client.IndexerFunc {
		return func(obj client.Object) []string {
			ici, ok := obj.(*v1alpha1.ImageClusterInstall)
			if !ok || ici.Spec.BareMetalHostRef == nil {
				return nil
			}
			return []string{field(ici.Spec.BareMetalHostRef)}
		}
	}
	return b.
		WithIndex(&v1alpha1.ImageClusterInstall{}, ".spec.bareMetalHostRef.name",
			index(func(ref *v1alpha1.BareMetalHostReference) string { return ref.Name })).
		WithIndex(&v1alpha1.ImageClusterInstall{}, ".spec.bareMetalHostRef.namespace",
			index(func(ref *v1alpha1.BareMetalHostReference) string { return ref.Namespace }))
}

// An ImageClusterInstall must not change, reboot or detach the image of a host whose
// DataImage another ImageClusterInstall created.
var _ = Describe("DataImage ownership", func() {
	var (
		ctx     = context.Background()
		c       client.Client
		r       *ImageClusterInstallReconciler
		dataDir string
		ici     *v1alpha1.ImageClusterInstall
		hostKey = types.NamespacedName{Namespace: "hosts", Name: "host-0"}
	)

	createForeignDataImage := func() {
		Expect(c.Create(ctx, &bmh_v1alpha1.DataImage{
			ObjectMeta: metav1.ObjectMeta{
				Name:        hostKey.Name,
				Namespace:   hostKey.Namespace,
				Annotations: map[string]string{dataImageOwnerAnnotation: "hosts/owner"},
			},
			Spec: bmh_v1alpha1.DataImageSpec{URL: "https://example.com/other.iso"},
		})).To(Succeed())
	}
	getHost := func() *bmh_v1alpha1.BareMetalHost {
		host := &bmh_v1alpha1.BareMetalHost{}
		Expect(c.Get(ctx, hostKey, host)).To(Succeed())
		return host
	}

	BeforeEach(func() {
		c = FakeClientWithTimestamp{Client: withHostRefIndexes(fakeclient.NewClientBuilder()).
			WithScheme(scheme.Scheme).
			WithStatusSubresource(&v1alpha1.ImageClusterInstall{}).
			Build()}
		var err error
		dataDir, err = os.MkdirTemp("", "dataimage_owner_test")
		Expect(err).NotTo(HaveOccurred())
		r = &ImageClusterInstallReconciler{
			Client:          c,
			NoncachedClient: c,
			Scheme:          scheme.Scheme,
			Log:             logrus.New(),
			BaseURL:         "https://images.example.com",
			Options:         &ImageClusterInstallReconcilerOptions{DataDir: dataDir},
		}
		Expect(c.Create(ctx, &bmh_v1alpha1.BareMetalHost{
			ObjectMeta: metav1.ObjectMeta{Name: hostKey.Name, Namespace: hostKey.Namespace},
			Spec:       bmh_v1alpha1.BareMetalHostSpec{AutomatedCleaningMode: bmh_v1alpha1.CleaningModeMetadata},
		})).To(Succeed())
		ici = &v1alpha1.ImageClusterInstall{
			ObjectMeta: metav1.ObjectMeta{
				Name:       "ici",
				Namespace:  "tenant",
				UID:        types.UID(uuid.New().String()),
				Finalizers: []string{clusterInstallFinalizerName},
			},
			Spec: v1alpha1.ImageClusterInstallSpec{
				ClusterDeploymentRef: &corev1.LocalObjectReference{Name: "ici"},
				BareMetalHostRef:     &v1alpha1.BareMetalHostReference{Name: hostKey.Name, Namespace: hostKey.Namespace},
			},
		}
		Expect(c.Create(ctx, &hivev1.ClusterDeployment{
			ObjectMeta: metav1.ObjectMeta{Name: "ici", Namespace: "tenant"},
		})).To(Succeed())
	})

	AfterEach(func() {
		Expect(os.RemoveAll(dataDir)).To(Succeed())
	})

	It("does not touch a host whose DataImage another ImageClusterInstall created", func() {
		createForeignDataImage()
		Expect(c.Create(ctx, ici)).To(Succeed())

		res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ici.Namespace, Name: ici.Name}})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.RequeueAfter).NotTo(BeZero(), "it must notice when the host is released")

		got := &v1alpha1.ImageClusterInstall{}
		Expect(c.Get(ctx, types.NamespacedName{Namespace: ici.Namespace, Name: ici.Name}, got)).To(Succeed())
		cond := findCondition(got.Status.Conditions, hivev1.ClusterInstallRequirementsMet)
		Expect(cond.Reason).To(Equal(v1alpha1.ConfigurationFailedReason))
		Expect(cond.Message).To(ContainSubstring("already used by ImageClusterInstall hosts/owner"))
		Expect(getHost().Spec.AutomatedCleaningMode).To(Equal(bmh_v1alpha1.CleaningModeMetadata))
		Expect(getHost().Labels).NotTo(HaveKey(backupLabel))
	})

	It("does not take the host of an installed cluster whose DataImage was cleaned up", func() {
		installed := &v1alpha1.ImageClusterInstall{
			ObjectMeta: metav1.ObjectMeta{Name: "owner", Namespace: "hosts", Finalizers: []string{clusterInstallFinalizerName}},
			Spec:       v1alpha1.ImageClusterInstallSpec{BareMetalHostRef: ici.Spec.BareMetalHostRef.DeepCopy()},
		}
		Expect(c.Create(ctx, installed)).To(Succeed())
		user, err := r.otherHostUser(ctx, ici)
		Expect(err).NotTo(HaveOccurred())
		Expect(user).To(BeEmpty(), "the other ImageClusterInstall has not used the host yet")

		installed.Status.BareMetalHostRef = installed.Spec.BareMetalHostRef.DeepCopy()
		Expect(c.Status().Update(ctx, installed)).To(Succeed())
		user, err = r.otherHostUser(ctx, ici)
		Expect(err).NotTo(HaveOccurred())
		Expect(user).To(Equal("ImageClusterInstall hosts/owner"))
		user, err = r.otherHostUser(ctx, installed)
		Expect(err).NotTo(HaveOccurred())
		Expect(user).To(BeEmpty(), "the host is its own")

		Expect(c.Delete(ctx, installed)).To(Succeed())
		user, err = r.otherHostUser(ctx, ici)
		Expect(err).NotTo(HaveOccurred())
		Expect(user).To(BeEmpty(), "the host is free once the other ImageClusterInstall is deleted")
	})

	It("treats an old DataImage without an owner as its own when it recorded the host", func() {
		dataImage := &bmh_v1alpha1.DataImage{
			ObjectMeta: metav1.ObjectMeta{Name: hostKey.Name, Namespace: hostKey.Namespace},
			Spec:       bmh_v1alpha1.DataImageSpec{URL: "https://example.com/images/tenant/uid-before-restore.iso"},
		}
		Expect(dataImageOwnedBy(dataImage, ici)).To(BeFalse())
		ici.Status.BareMetalHostRef = ici.Spec.BareMetalHostRef.DeepCopy()
		Expect(dataImageOwnedBy(dataImage, ici)).To(BeTrue())
	})

	It("does not reuse another ImageClusterInstall's DataImage", func() {
		createForeignDataImage()
		_, _, err := r.ensureBMHDataImage(ctx, r.Log, ici, getHost(), "https://images.example.com/x.iso")
		Expect(err).To(MatchError(ContainSubstring("belongs to another ImageClusterInstall")))
	})

	It("does not wait for another ImageClusterInstall's DataImage in post-cleanup", func() {
		createForeignDataImage()
		ici.Annotations = map[string]string{postCleanupAnnotation: postCleanupAnnotationValue}
		res, err := handlePostCleanup(ctx, c, r.Log, ici)
		Expect(err).NotTo(HaveOccurred())
		Expect(res.IsZero()).To(BeTrue())
		Expect(c.Get(ctx, hostKey, &bmh_v1alpha1.DataImage{})).To(Succeed())
	})

	It("leaves another ImageClusterInstall's DataImage and host alone on delete", func() {
		createForeignDataImage()
		Expect(c.Create(ctx, ici)).To(Succeed())
		now := metav1.Now()
		ici.DeletionTimestamp = &now

		_, _, err := r.handleFinalizer(ctx, r.Log, ici)
		Expect(err).NotTo(HaveOccurred())
		Expect(c.Get(ctx, hostKey, &bmh_v1alpha1.DataImage{})).To(Succeed())
		Expect(getHost().Annotations).NotTo(HaveKey(rebootAnnotation))
	})

	It("does not delete a DataImage that replaced its own after the ownership check", func() {
		dataImage := func(uid types.UID, owner string) *bmh_v1alpha1.DataImage {
			return &bmh_v1alpha1.DataImage{ObjectMeta: metav1.ObjectMeta{
				Name:        hostKey.Name,
				Namespace:   hostKey.Namespace,
				UID:         uid,
				Annotations: map[string]string{dataImageOwnerAnnotation: owner},
			}}
		}
		Expect(c.Create(ctx, dataImage("old", "tenant/ici"))).To(Succeed())

		replaced := false
		racing := interceptor.NewClient(fakeclient.NewClientBuilder().WithScheme(scheme.Scheme).Build(), interceptor.Funcs{
			Get: func(ctx context.Context, _ client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				err := c.Get(ctx, key, obj, opts...)
				if _, ok := obj.(*bmh_v1alpha1.DataImage); ok && !replaced {
					replaced = true
					Expect(c.Delete(ctx, dataImage("old", ""))).To(Succeed())
					Expect(c.Create(ctx, dataImage("new", "hosts/owner"))).To(Succeed())
				}
				return err
			},
			// The fake client ignores the UID precondition, so check it like the API server does.
			Delete: func(ctx context.Context, _ client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				current := &bmh_v1alpha1.DataImage{}
				Expect(c.Get(ctx, client.ObjectKeyFromObject(obj), current)).To(Succeed())
				options := (&client.DeleteOptions{}).ApplyOptions(opts)
				if p := options.Preconditions; p != nil && p.UID != nil && *p.UID != current.UID {
					return k8sapierrors.NewConflict(schema.GroupResource{Resource: "dataimages"}, obj.GetName(), nil)
				}
				return c.Delete(ctx, obj, opts...)
			},
			Patch: func(ctx context.Context, _ client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				return c.Patch(ctx, obj, patch, opts...)
			},
		})

		_, err := removeBMHDataImage(ctx, racing, r.Log, ici, hostKey)
		Expect(k8sapierrors.IsConflict(err)).To(BeTrue())
		left := &bmh_v1alpha1.DataImage{}
		Expect(c.Get(ctx, hostKey, left)).To(Succeed())
		Expect(left.UID).To(Equal(types.UID("new")))
		Expect(getHost().Annotations).NotTo(HaveKey(rebootAnnotation))
	})

	It("records the owner on a new DataImage", func() {
		_, _, err := r.ensureBMHDataImage(ctx, r.Log, ici, getHost(), "https://images.example.com/x.iso")
		Expect(err).NotTo(HaveOccurred())
		dataImage := &bmh_v1alpha1.DataImage{}
		Expect(c.Get(ctx, hostKey, dataImage)).To(Succeed())
		Expect(dataImage.Annotations).To(HaveKeyWithValue(dataImageOwnerAnnotation, "tenant/ici"))
	})
})

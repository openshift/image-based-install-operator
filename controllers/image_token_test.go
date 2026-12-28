package controllers

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	bmh_v1alpha1 "github.com/metal3-io/baremetal-operator/apis/metal3.io/v1alpha1"
	"github.com/sirupsen/logrus"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	fakeclient "sigs.k8s.io/controller-runtime/pkg/client/fake"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/openshift/image-based-install-operator/api/v1alpha1"
)

var _ = Describe("configImageURL", func() {
	const baseURL = "https://images.example.com"

	var (
		ctx       = context.Background()
		c         client.Client
		r         *ImageClusterInstallReconciler
		dataDir   string
		ici       *v1alpha1.ImageClusterInstall
		bmh       *bmh_v1alpha1.BareMetalHost
		tokenPath string
	)

	BeforeEach(func() {
		c = fakeclient.NewClientBuilder().WithScheme(scheme.Scheme).Build()
		var err error
		dataDir, err = os.MkdirTemp("", "image_token_test")
		Expect(err).NotTo(HaveOccurred())
		r = &ImageClusterInstallReconciler{
			Client:  c,
			Scheme:  scheme.Scheme,
			Log:     logrus.New(),
			BaseURL: baseURL,
			Options: &ImageClusterInstallReconcilerOptions{DataDir: dataDir},
		}
		ici = &v1alpha1.ImageClusterInstall{ObjectMeta: metav1.ObjectMeta{
			Name: "ici", Namespace: "tenant", UID: "0c6f8a52-3c4e-4b8a-9d5e-2f1a7b6c9d10",
		}}
		bmh = &bmh_v1alpha1.BareMetalHost{ObjectMeta: metav1.ObjectMeta{Name: "host", Namespace: "hosts"}}
		tokenPath = ImageTokenPath(filepath.Join(dataDir, "namespaces"), ici.Namespace, string(ici.UID))
	})

	AfterEach(func() {
		Expect(os.RemoveAll(dataDir)).To(Succeed())
	})

	tokenURL := func(token string) string {
		return fmt.Sprintf("%s/images/%s/%s/%s.iso", baseURL, ici.Namespace, ici.UID, token)
	}
	readToken := func() string {
		content, err := os.ReadFile(tokenPath)
		Expect(err).NotTo(HaveOccurred())
		return string(content)
	}
	createDataImage := func(url string) {
		Expect(c.Create(ctx, &bmh_v1alpha1.DataImage{
			ObjectMeta: metav1.ObjectMeta{Name: bmh.Name, Namespace: bmh.Namespace},
			Spec:       bmh_v1alpha1.DataImageSpec{URL: url},
		})).To(Succeed())
	}

	dataImageURL := func() string {
		dataImage := &bmh_v1alpha1.DataImage{}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(bmh), dataImage)).To(Succeed())
		return dataImage.Spec.URL
	}

	It("puts a random token in the URL and a private token file, and keeps it", func() {
		u, err := r.configImageURL(ctx, ici, bmh)
		Expect(err).NotTo(HaveOccurred())

		token := readToken()
		Expect(ValidImageToken(token)).To(BeTrue())
		Expect(u).To(Equal(tokenURL(token)))
		info, err := os.Stat(tokenPath)
		Expect(err).NotTo(HaveOccurred())
		Expect(info.Mode().Perm()).To(Equal(os.FileMode(0600)))

		again, err := r.configImageURL(ctx, ici, bmh)
		Expect(err).NotTo(HaveOccurred())
		Expect(again).To(Equal(u))
	})

	It("gives every installation a different token", func() {
		_, err := r.configImageURL(ctx, ici, bmh)
		Expect(err).NotTo(HaveOccurred())
		first := readToken()

		Expect(os.Remove(tokenPath)).To(Succeed())
		_, err = r.configImageURL(ctx, ici, bmh)
		Expect(err).NotTo(HaveOccurred())
		Expect(readToken()).NotTo(Equal(first))
	})

	It("restores the token from the existing DataImage after the data directory was lost", func() {
		token := strings.Repeat("ab", 32)
		createDataImage(tokenURL(token))

		u, err := r.configImageURL(ctx, ici, bmh)
		Expect(err).NotTo(HaveOccurred())
		Expect(u).To(Equal(tokenURL(token)))
		Expect(readToken()).To(Equal(token))
	})

	It("updates a DataImage created before the URL had a token", func() {
		createDataImage(fmt.Sprintf("%s/images/%s/%s.iso", baseURL, ici.Namespace, ici.UID))

		u, err := r.configImageURL(ctx, ici, bmh)
		Expect(err).NotTo(HaveOccurred())
		Expect(u).To(Equal(tokenURL(readToken())))
		Expect(dataImageURL()).To(Equal(u))

		again, err := r.configImageURL(ctx, ici, bmh)
		Expect(err).NotTo(HaveOccurred())
		Expect(again).To(Equal(u))
	})

	DescribeTable("leaves a DataImage that belongs to another installation alone", func(suffix string) {
		foreignURL := baseURL + "/images/other/11111111-2222-3333-4444-555555555555" + suffix
		createDataImage(foreignURL)

		u, err := r.configImageURL(ctx, ici, bmh)
		Expect(err).NotTo(HaveOccurred())
		Expect(u).To(Equal(tokenURL(readToken())))
		Expect(dataImageURL()).To(Equal(foreignURL))
	},
		Entry("with a token", "/"+strings.Repeat("ef", 32)+".iso"),
		Entry("without a token", ".iso"),
	)
})

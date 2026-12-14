package imageserver

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/sirupsen/logrus"

	"github.com/openshift/image-based-install-operator/controllers"
)

func TestImageServer(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "ImagerServer Suite")
}

var _ = Describe("ServeHttp", func() {
	var (
		server *httptest.Server
		client *http.Client

		tempDir    string
		workDir    string
		configsDir string

		namespace = "image-based-install-operator"
		name      = "config"
		token     = strings.Repeat("0123456789abcdef", 4)
	)

	BeforeEach(func() {
		// create system data directories
		var err error
		tempDir, err = os.MkdirTemp("", "imageserver_test")
		Expect(err).NotTo(HaveOccurred())
		workDir = filepath.Join(tempDir, "workdir")
		Expect(os.MkdirAll(workDir, 0700)).To(Succeed())
		configsDir = filepath.Join(tempDir, "configdir")
		Expect(os.MkdirAll(configsDir, 0700)).To(Succeed())

		// create http server
		s := &Handler{
			Log:        logrus.New(),
			WorkDir:    workDir,
			ConfigsDir: configsDir,
		}
		server = httptest.NewServer(s)
		client = server.Client()

		// create test data
		filesDir := filepath.Join(configsDir, namespace, name, controllers.FilesDir, controllers.ClusterConfigDir)
		Expect(os.MkdirAll(filepath.Join(filesDir, "testDir"), 0700)).To(Succeed())

		Expect(os.WriteFile(filepath.Join(filesDir, controllers.IsoName), []byte("content1"), 0600)).To(Succeed())
		Expect(os.WriteFile(controllers.ImageTokenPath(configsDir, namespace, name), []byte(token), 0600)).To(Succeed())
	})

	AfterEach(func() {
		Expect(os.RemoveAll(tempDir)).To(Succeed())
	})

	get := func(path string) int {
		u, err := url.JoinPath(server.URL, path)
		Expect(err).NotTo(HaveOccurred())
		resp, err := client.Get(u)
		Expect(err).NotTo(HaveOccurred())
		defer resp.Body.Close()
		return resp.StatusCode
	}

	It("fails for non-matching path format", func() {
		Expect(get("/things/stuff")).To(Equal(http.StatusNotFound))
	})

	It("fails for non-existing configs", func() {
		Expect(os.MkdirAll(filepath.Join(configsDir, namespace, "missing"), 0700)).To(Succeed())
		Expect(os.WriteFile(controllers.ImageTokenPath(configsDir, namespace, "missing"), []byte(token), 0600)).To(Succeed())

		Expect(get(fmt.Sprintf("images/%s/missing/%s.iso", namespace, token))).To(Equal(http.StatusNotFound))
	})

	It("serves the image only with the right token", func() {
		Expect(get(fmt.Sprintf("images/%s/%s/%s.iso", namespace, name, token))).To(Equal(http.StatusOK))
		Expect(get(fmt.Sprintf("images/%s/%s/%s.iso", namespace, name, strings.Repeat("f", 64)))).To(Equal(http.StatusNotFound))
	})

	It("refuses the path without a token", func() {
		Expect(get(fmt.Sprintf("images/%s/%s.iso", namespace, name))).To(Equal(http.StatusNotFound))
	})

	It("refuses an image that has no token file", func() {
		Expect(os.Remove(controllers.ImageTokenPath(configsDir, namespace, name))).To(Succeed())

		Expect(get(fmt.Sprintf("images/%s/%s/%s.iso", namespace, name, token))).To(Equal(http.StatusNotFound))
	})

	It("rejects a parent directory in the path", func() {
		for _, path := range []string{"/images/../uid/", "/images/ns/../"} {
			_, _, _, ok := parseImagePath(path + token + ".iso")
			Expect(ok).To(BeFalse(), path)
		}
	})
})

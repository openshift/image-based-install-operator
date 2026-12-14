package imageserver

import (
	"bytes"
	"crypto/subtle"
	"net/http"
	"os"
	"path/filepath"
	"regexp"

	"github.com/sirupsen/logrus"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/openshift/image-based-install-operator/controllers"
)

type Handler struct {
	Log        logrus.FieldLogger
	WorkDir    string
	ConfigsDir string
}

// /images/<namespace>/<uid>/<token>.iso
var pathRegexp = regexp.MustCompile(`^/images/([^/]+)/([^/]+)/([^/]+)\.iso$`)

// ServeHTTP serves the configuration image of an ImageClusterInstall. The image holds the
// cluster's private keys and pull secret, so the request must carry the image's token.
// Every refusal is a 404 so that the response does not reveal whether an image exists.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	namespace, uid, token, ok := parseImagePath(r.URL.Path)
	if !ok {
		// The path can hold a valid token, so it is not logged.
		h.Log.Error("failed to parse image path")
		http.NotFound(w, r)
		return
	}

	if !h.authorized(namespace, uid, token) {
		h.Log.Infof("refusing image request for ImageClusterInstall %s/%s: wrong token", namespace, uid)
		http.NotFound(w, r)
		return
	}

	h.Log.Infof("Serving image for ImageClusterInstall %s/%s", namespace, uid)
	outPath := filepath.Join(controllers.GetClusterConfigDir(h.ConfigsDir, namespace, uid), controllers.IsoName)
	if _, err := os.Stat(outPath); err != nil {
		h.Log.WithError(err).Error("failed to find iso file")
		http.NotFound(w, r)
		return
	}
	http.ServeFile(w, r, outPath)
}

// parseImagePath extracts the namespace, ImageClusterInstall UID and token from a request
// path. The namespace and UID become file path segments, so they must be valid DNS-1123
// labels, which also rules out "." and "..".
func parseImagePath(path string) (namespace, uid, token string, ok bool) {
	m := pathRegexp.FindStringSubmatch(path)
	if m == nil || !controllers.ValidImageToken(m[3]) ||
		len(validation.IsDNS1123Label(m[1])) > 0 || len(validation.IsDNS1123Label(m[2])) > 0 {
		return "", "", "", false
	}
	return m[1], m[2], m[3], true
}

// authorized checks the request token against the token file. An image without a token file
// is not served.
func (h *Handler) authorized(namespace, uid, token string) bool {
	// namespace and uid were checked to be DNS-1123 labels in parseImagePath.
	expected, err := os.ReadFile(controllers.ImageTokenPath(h.ConfigsDir, namespace, uid)) //nolint:gosec // G703: see above
	if err != nil {
		if !os.IsNotExist(err) {
			h.Log.WithError(err).Errorf("failed to read image token for ImageClusterInstall %s/%s", namespace, uid)
		}
		return false
	}
	return subtle.ConstantTimeCompare([]byte(token), bytes.TrimSpace(expected)) == 1
}

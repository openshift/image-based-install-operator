package controllers

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	bmh_v1alpha1 "github.com/metal3-io/baremetal-operator/apis/metal3.io/v1alpha1"
	k8sapierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/openshift/image-based-install-operator/api/v1alpha1"
)

// The configuration image holds the cluster's private keys and pull secret, and the BMC that
// downloads it cannot authenticate. So its URL carries a random token that the image server
// checks. The token is only stored in the DataImage URL and in a file next to the image.
const imageTokenFileName = "image-token"

var imageTokenRegexp = regexp.MustCompile(`^[0-9a-f]{64}$`)

// ImageTokenPath returns the token file for the ImageClusterInstall with the given namespace
// and UID. It is outside the directory rebuilt on image regeneration and is removed with the
// rest of the ImageClusterInstall's data on deletion.
func ImageTokenPath(namespacesDir, namespace, uid string) string {
	return filepath.Join(namespacesDir, namespace, uid, imageTokenFileName)
}

// ValidImageToken reports whether token has the format of a generated token.
func ValidImageToken(token string) bool {
	return imageTokenRegexp.MatchString(token)
}

// configImageURL returns the URL the host downloads its configuration image from and writes
// the token file the image server checks it against.
//
// The data directory does not survive a pod restart, so an existing DataImage of this
// ImageClusterInstall keeps its token. One created before the URL had a token is updated to
// the new URL, because the image server no longer serves the old one.
func (r *ImageClusterInstallReconciler) configImageURL(ctx context.Context, ici *v1alpha1.ImageClusterInstall, bmh *bmh_v1alpha1.BareMetalHost) (string, error) {
	tokenPath := ImageTokenPath(filepath.Join(r.Options.DataDir, "namespaces"), ici.Namespace, string(ici.UID))

	dataImage, err := getDataImage(ctx, r.Client, bmh.Namespace, bmh.Name)
	if err != nil && !k8sapierrors.IsNotFound(err) {
		return "", err
	}

	dataImageExists := err == nil && dataImage.DeletionTimestamp.IsZero()

	token := ""
	if dataImageExists {
		token = imageTokenFromURL(dataImage.Spec.URL, ici)
	}
	if token == "" {
		if content, readErr := os.ReadFile(tokenPath); readErr == nil && ValidImageToken(string(bytes.TrimSpace(content))) {
			token = string(bytes.TrimSpace(content))
		} else {
			buf := make([]byte, 32)
			if _, randErr := rand.Read(buf); randErr != nil {
				return "", fmt.Errorf("failed to generate image token: %w", randErr)
			}
			token = hex.EncodeToString(buf)
		}
	}

	imageURL, err := url.JoinPath(r.BaseURL, "images", ici.Namespace, string(ici.UID), token+".iso")
	if err != nil {
		return "", fmt.Errorf("failed to build the image URL from base URL %q: %w", r.BaseURL, err)
	}

	// The old image may already be attached. The baremetal-operator only looks at the URL when it
	// powers the host on, so a running host is not disturbed. If it does power the host on before the
	// installation is done, it detaches the image and attaches it again from the new URL. The attached
	// URL in the DataImage status can't be used to skip this, because the baremetal-operator sets it
	// before it knows that the download worked.
	//
	// Write the token file only after this. Once that file exists, Reconcile does nothing more for an
	// installation that has started, so a failed patch would not be retried.
	if dataImageExists && isTokenlessImageURL(dataImage.Spec.URL, ici) {
		patch := client.MergeFromWithOptions(dataImage.DeepCopy(), client.MergeFromWithOptimisticLock{})
		dataImage.Spec.URL = imageURL
		if err := r.Patch(ctx, dataImage, patch); err != nil {
			return "", fmt.Errorf("failed to add the image token to the URL of DataImage %s/%s: %w", dataImage.Namespace, dataImage.Name, err)
		}
	}

	if err := writeImageToken(tokenPath, token); err != nil {
		return "", err
	}
	return imageURL, nil
}

// isTokenlessImageURL reports whether rawURL is the configuration image URL that versions
// without image tokens gave ici.
func isTokenlessImageURL(rawURL string, ici *v1alpha1.ImageClusterInstall) bool {
	u, err := url.Parse(rawURL)
	if err != nil || ici.UID == "" {
		return false
	}
	return strings.HasSuffix(u.Path, "/images/"+ici.Namespace+"/"+string(ici.UID)+".iso")
}

// imageTokenFromURL returns the token from a configuration image URL of ici, or "" when the
// URL has no token or belongs to another ImageClusterInstall.
func imageTokenFromURL(rawURL string, ici *v1alpha1.ImageClusterInstall) string {
	u, err := url.Parse(rawURL)
	if err != nil || ici.UID == "" {
		return ""
	}
	prefix := "/images/" + ici.Namespace + "/" + string(ici.UID) + "/"
	i := strings.LastIndex(u.Path, prefix)
	if i < 0 {
		return ""
	}
	token := strings.TrimSuffix(u.Path[i+len(prefix):], ".iso")
	if !ValidImageToken(token) {
		return ""
	}
	return token
}

func writeImageToken(path, token string) error {
	if current, err := os.ReadFile(path); err == nil && string(bytes.TrimSpace(current)) == token {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return fmt.Errorf("failed to create image token directory: %w", err)
	}
	// Write and rename so the image server never reads a partial token. The path is built
	// from the ImageClusterInstall namespace and UID, which the API server sets.
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(token), 0600); err != nil { //nolint:gosec // G703: see above
		return fmt.Errorf("failed to write image token file: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		return fmt.Errorf("failed to write image token file: %w", err)
	}
	return nil
}

package shared

import (
	"regexp"
	"testing"
)

// Every image the operator puts in a pod by default must carry a digest: a
// tag alone can be re-pushed, which would change what runs on a pod restart.
func TestDefaultImagesAreDigestPinned(t *testing.T) {
	pinned := regexp.MustCompile(`^[^@]+@sha256:[0-9a-f]{64}$`)
	for name, image := range map[string]string{
		"DefaultFreqtradeImage": DefaultFreqtradeImage,
		"InitUserDataImage":     InitUserDataImage,
	} {
		if !pinned.MatchString(image) {
			t.Errorf("%s: expected an image pinned by a full sha256 digest, got %q", name, image)
		}
	}
}

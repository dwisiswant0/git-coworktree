//go:build !darwin && !linux && !windows

package reflink_test

import (
	"os"
	"testing"

	"go.dw1.io/git-coworktree/internal/reflink" //nolint:depguard // the package under test; the default depguard list denies every import
)

func TestNoPrimitive(t *testing.T) {
	t.Parallel()

	if reflink.Supported {
		t.Fatal("Supported = true on a build without a primitive")
	}

	err := reflink.CloneFile(&os.File{}, &os.File{}, "x", 0o644)
	if !reflink.IsUnsupported(err) {
		t.Errorf("CloneFile = %v, want unsupported", err)
	}

	err = reflink.CloneDir(&os.File{}, &os.File{}, "x")
	if !reflink.IsUnsupported(err) {
		t.Errorf("CloneDir = %v, want unsupported", err)
	}
}

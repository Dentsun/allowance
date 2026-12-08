//go:build images

// Package images_test checks the built gateway image. make images-arm64-check builds the arm64 image and runs it.
package images_test

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

// The arm64 image's binary starts under emulation and reports linux/arm64, so an amd64 image cannot pass.
func TestImages_ArmBinaryStarts(t *testing.T) {
	img := os.Getenv("ALLOWANCE_ARM64_IMAGE")
	if img == "" {
		t.Fatal("set ALLOWANCE_ARM64_IMAGE to the arm64 gateway image; make images-arm64-check does")
	}
	out, err := exec.Command("docker", "run", "--rm", "--platform", "linux/arm64", img, "--version").CombinedOutput() //nolint:gosec // G204: the image name comes from the make target
	if err != nil {
		t.Fatalf("docker run %s --version: %v\n%s", img, err, out)
	}
	if !strings.Contains(string(out), "linux/arm64") {
		t.Errorf("the image reports %q, want linux/arm64", strings.TrimSpace(string(out)))
	}
}

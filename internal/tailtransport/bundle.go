//go:build tailcatbundle

package tailtransport

import (
	"bytes"
	"crypto/sha256"
	_ "embed"
	"fmt"
	"os"
	"path/filepath"
)

// Replaced by the build script's private Go overlay, never committed as a binary.
//
//go:embed helper.payload
var helper []byte

func Helper(dir string) (string, error) {
	if len(helper) < 4 || !bytes.Equal(helper[:4], []byte{0x7f, 'E', 'L', 'F'}) {
		return "", fmt.Errorf("invalid bundled Tailcat helper")
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	sum := sha256.Sum256(helper)
	name := filepath.Join(dir, fmt.Sprintf("tailcat-%x", sum[:12]))
	if b, err := os.ReadFile(name); err == nil && bytes.Equal(b, helper) {
		if err := os.Chmod(name, 0700); err != nil {
			return "", err
		}
		return name, nil
	}
	f, err := os.CreateTemp(dir, ".tailcat-")
	if err != nil {
		return "", err
	}
	defer os.Remove(f.Name())
	if err = f.Chmod(0700); err == nil {
		_, err = f.Write(helper)
	}
	closeErr := f.Close()
	if err != nil {
		return "", err
	}
	if closeErr != nil {
		return "", closeErr
	}
	if err = os.Rename(f.Name(), name); err != nil {
		return "", err
	}
	return name, nil
}

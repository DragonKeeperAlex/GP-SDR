//go:build !darwin && !linux

package releasepolicy

import "errors"

func fileIdentity(string) (string, error) {
	return "", errors.New("native application transaction unavailable on this platform")
}

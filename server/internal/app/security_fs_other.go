//go:build !linux

package app

// Platform credential editing uses Keychain on macOS. The local bootstrap uses
// the private per-user OS configuration directory and verified regular files.
func checkCredentialFilesystem(path string) error { return nil }

//go:build unix

package lazycloud

import (
	"fmt"
	"os"
	"syscall"
)

const configFileMode = 0o600

func openProfiles(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0) //nolint:gosec,wrapcheck // The path is the user's own setting, and readConfig names it.
}

func keepPrivate(file *os.File, info os.FileInfo) error {
	if status, ok := info.Sys().(*syscall.Stat_t); !ok || int64(status.Uid) != int64(os.Getuid()) {
		return &ConfigurationError{Message: "profile config is owned by another user: " + file.Name()}
	}
	if info.Mode().Perm() == configFileMode {
		return nil
	}
	if err := file.Chmod(configFileMode); err != nil {
		return fmt.Errorf("restrict the profile config to its owner: %w", err)
	}
	return nil
}

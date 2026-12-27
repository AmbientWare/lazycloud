package lazycloud

import "os"

func openProfiles(path string) (*os.File, error) {
	return os.Open(path) //nolint:gosec,wrapcheck // The path is the user's own setting, and readConfig names it.
}

// keepPrivate has nothing to do: a Windows user's directory is private to them
// by its access list, which a file made in it inherits.
func keepPrivate(*os.File, os.FileInfo) error { return nil }

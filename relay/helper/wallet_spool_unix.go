//go:build !windows

package helper

import "os"

func newWalletResponseFile() (*os.File, error) {
	file, err := os.CreateTemp("", "new-api-response-*")
	if err != nil {
		return nil, err
	}
	// An unlinked open descriptor is also reclaimed on abrupt process exit.
	if err := os.Remove(file.Name()); err != nil {
		file.Close()
		return nil, err
	}
	return file, nil
}

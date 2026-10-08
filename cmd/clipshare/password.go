package main

import (
	"errors"
	"fmt"

	"github.com/Brijesh-Thakkar/clipshare/pkg/secret"
)

// resolvePassword loads the pre-shared password from the file named by -password-file ("-" reads stdin). It is the only way to supply it:
// the -password flag was removed (see CHANGELOG.md) because a secret on the command line is visible to every local user.
func resolvePassword(filePath string, loader secret.Loader) (string, error) {
	if filePath == "" {
		return "", errors.New("a password is required: use -password-file <path> (a file only you can read), or -password-file - to read it from stdin")
	}

	pw, err := loader.Load(filePath)
	if err != nil {
		return "", fmt.Errorf("-password-file: %w", err)
	}

	return pw, nil
}

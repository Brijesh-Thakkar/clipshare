package main

import (
	"errors"
	"fmt"
	"io"

	"github.com/Brijesh-Thakkar/clipshare/pkg/secret"
)

// resolvePassword picks the pre-shared password from -password-file
// (preferred) or the deprecated -password flag. Warnings go to warn.
func resolvePassword(
	flagValue string,
	filePath string,
	loader secret.Loader,
	warn io.Writer,
) (string, error) {
	switch {
	case flagValue != "" && filePath != "":
		return "", errors.New("use only one of -password and -password-file")

	case filePath != "":
		pw, err := loader.Load(filePath)
		if err != nil {
			return "", fmt.Errorf("-password-file: %w", err)
		}
		return pw, nil

	case flagValue != "":
		fmt.Fprintln(warn, "WARNING: -password is DEPRECATED and insecure: the password is visible to "+
			"every local user via `ps` and /proc/<pid>/cmdline, and is saved in your shell history. "+
			"Use -password-file <path> (mode 0600) or -password-file - to read it from stdin.")
		return flagValue, nil

	default:
		return "", errors.New("a password is required: use -password-file <path> (or - for stdin)")
	}
}

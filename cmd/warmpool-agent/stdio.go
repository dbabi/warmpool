package main

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
)

// linkStdio adds the fd and std* links under dev that an init system
// normally creates; devtmpfs holds only device nodes.
func linkStdio(dev string) error {
	for name, target := range map[string]string{
		"fd":     "/proc/self/fd",
		"stdin":  "/proc/self/fd/0",
		"stdout": "/proc/self/fd/1",
		"stderr": "/proc/self/fd/2",
	} {
		if err := os.Symlink(target, filepath.Join(dev, name)); err != nil && !errors.Is(err, fs.ErrExist) {
			return err
		}
	}
	return nil
}

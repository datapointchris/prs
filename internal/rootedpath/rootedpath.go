// Package rootedpath reads a path a person wrote in a file or a variable prs reads.
package rootedpath

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Expand is path with a leading ~ read as the home directory. It refuses a path that is
// neither absolute nor ~-rooted, because one written in a file has no directory to be
// relative to. ~ stands for home only alone or before a slash, so ~name is refused rather
// than read as a directory inside home.
func Expand(path string) (string, error) {
	if rest, ok := strings.CutPrefix(path, "~"); ok && (rest == "" || rest[0] == '/') {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		return filepath.Join(home, rest), nil
	}
	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("%q is neither absolute nor ~-rooted", path)
	}
	return path, nil
}

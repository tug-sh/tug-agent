// Package sandbox owns the agent's data directory and confines every file
// operation to the managed apps tree.
package sandbox

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

var root = filepath.Join(DataDir(), "apps")

// DataDir returns the base directory for agent state, honouring TUG_DATA_DIR
// and falling back to a home directory path in development.
func DataDir() string {
	if env := os.Getenv("TUG_DATA_DIR"); env != "" {
		return env
	}
	if os.Getenv("ENV") == "development" {
		home, err := os.UserHomeDir()
		if err == nil {
			return filepath.Join(home, ".tug")
		}
	}
	return "/var/lib/tug"
}

// ResolvePath maps a dashboard supplied path onto the sandbox root and rejects
// any lexical ("..") or symlink escape outside the sandbox tree.
func ResolvePath(relativePath string) (string, error) {
	if strings.ContainsRune(relativePath, 0) {
		return "", errors.New("sandbox violation detected")
	}
	cleanInput := filepath.Clean(relativePath)
	if cleanInput == string(filepath.Separator) || cleanInput == "." {
		cleanInput = "."
	} else if strings.HasPrefix(cleanInput, string(filepath.Separator)) {
		// Treat absolute-style UI paths like "/foo/bar" as sandbox-relative.
		cleanInput = strings.TrimPrefix(cleanInput, string(filepath.Separator))
	}
	target := filepath.Join(root, cleanInput)

	relative, err := filepath.Rel(root, target)
	if err != nil {
		return "", fmt.Errorf("sandbox resolution failed: %w", err)
	}
	if relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) || filepath.IsAbs(relative) {
		return "", errors.New("sandbox violation detected")
	}

	// Verify canonical (symlink-resolved) containment so symlinks inside the
	// sandbox cannot escape onto the host filesystem.
	canonicalRoot := root
	if resolvedRoot, err := resolveLongestExisting(root); err == nil {
		canonicalRoot = resolvedRoot
	}
	if resolvedTarget, err := resolveLongestExisting(target); err == nil {
		relCanonical, relErr := filepath.Rel(canonicalRoot, resolvedTarget)
		if relErr != nil || relCanonical == ".." || strings.HasPrefix(relCanonical, ".."+string(filepath.Separator)) || filepath.IsAbs(relCanonical) {
			return "", errors.New("sandbox symlink violation detected")
		}
	}

	return target, nil
}

// resolveLongestExisting resolves symlinks on target or, if target does not yet
// exist, on its deepest existing ancestor and re-appends the remaining segments.
func resolveLongestExisting(target string) (string, error) {
	if resolved, err := filepath.EvalSymlinks(target); err == nil {
		return resolved, nil
	}
	var tail []string
	curr := target
	for {
		parent := filepath.Dir(curr)
		if parent == curr {
			return "", os.ErrNotExist
		}
		tail = append([]string{filepath.Base(curr)}, tail...)
		curr = parent
		if resolved, err := filepath.EvalSymlinks(curr); err == nil {
			parts := append([]string{resolved}, tail...)
			return filepath.Join(parts...), nil
		}
	}
}

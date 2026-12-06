package sandbox

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

const (
	maxSandboxReadBytes  = 4 << 20 // 4 MiB
	maxSandboxWriteBytes = 4 << 20 // 4 MiB
)

// FileManager performs file operations confined to the sandbox root.
type FileManager struct{}

func NewFileManager() *FileManager {
	return &FileManager{}
}

func (files *FileManager) List(relativePath string) ([]os.DirEntry, error) {
	path, err := ResolvePath(relativePath)
	if err != nil {
		return nil, err
	}
	return os.ReadDir(path)
}

func (files *FileManager) Read(relativePath string) ([]byte, error) {
	path, err := ResolvePath(relativePath)
	if err != nil {
		return nil, err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, errors.New("reading symlinks is not allowed")
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("only regular files can be read")
	}
	if info.Size() > maxSandboxReadBytes {
		return nil, fmt.Errorf("file exceeds maximum readable size (%d bytes)", maxSandboxReadBytes)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxSandboxReadBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxSandboxReadBytes {
		return nil, fmt.Errorf("file exceeds maximum readable size (%d bytes)", maxSandboxReadBytes)
	}
	return data, nil
}

func (files *FileManager) Write(relativePath string, data []byte, mode os.FileMode) error {
	if len(data) > maxSandboxWriteBytes {
		return fmt.Errorf("file exceeds maximum writable size (%d bytes)", maxSandboxWriteBytes)
	}
	path, err := ResolvePath(relativePath)
	if err != nil {
		return err
	}
	if info, statErr := os.Lstat(path); statErr == nil && info.Mode()&os.ModeSymlink != 0 {
		return errors.New("writing through symlinks is not allowed")
	}
	if mkErr := os.MkdirAll(filepath.Dir(path), 0o750); mkErr != nil {
		return fmt.Errorf("cannot create parent directory: %w", mkErr)
	}
	if writeErr := os.WriteFile(path, data, mode); writeErr != nil {
		return fmt.Errorf("cannot write sandbox file: %w", writeErr)
	}
	return nil
}

func (files *FileManager) Delete(relativePath string) error {
	path, err := ResolvePath(relativePath)
	if err != nil {
		return err
	}
	canonicalRoot := root
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		canonicalRoot = resolved
	}
	if filepath.Clean(path) == filepath.Clean(canonicalRoot) || filepath.Clean(path) == filepath.Clean(root) {
		return errors.New("cannot delete sandbox root")
	}
	return os.RemoveAll(path)
}

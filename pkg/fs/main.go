package fs

import (
	"os"

	"github.com/spf13/afero"
)

// FileSystem shadows afero.Fs to provide a common interface for file system operations.
type FileSystem interface {
	afero.Fs
}

// Exists shadows afero.Exists to check if a file exists in the file system.
func Exists(fs FileSystem, filePath string) (bool, error) {
	return afero.Exists(fs, filePath)
}

// ReadDir shadows afero.ReadDir to read the contents of a directory in the file system.
func ReadDir(fs FileSystem, dirPath string) ([]os.FileInfo, error) {
	return afero.ReadDir(fs, dirPath)
}

// ReadFile shadows afero.ReadFile to read a file from the file system.
func ReadFile(fs FileSystem, fileName string) ([]byte, error) {
	return afero.ReadFile(fs, fileName)
}

// Remove shadows afero.Remove to delete a file from the file system.
func Remove(fs FileSystem, filePath string) error {
	return fs.Remove(filePath)
}

// WriteFile shadows afero.WriteFile to write data to a file in the file system.
func WriteFile(fs FileSystem, filePath string, data []byte, perm os.FileMode) error {
	return afero.WriteFile(fs, filePath, data, perm)
}

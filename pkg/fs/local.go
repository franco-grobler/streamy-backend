package fs

import (
	"sync"

	"github.com/spf13/afero"
)

// Local file system abstraction using Afero.
var (
	local FileSystem
	once  sync.Once
)

// NewLocal Creates a new local filesystem singleton.
func NewLocal() FileSystem {
	once.Do(func() {
		local = afero.NewOsFs()
	})

	return local
}

// Package commentsmigrations embeds the SQL migrations for the comments module so
// that a migrator can apply them without the files being shipped alongside
// it.
package commentsmigrations

import (
	"embed"
	"io/fs"
)

//go:embed *.sql
var files embed.FS

// FS exposes the embedded migration files.
func FS() fs.FS {
	return files
}

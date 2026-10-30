// Package usersmigrations embeds the SQL migrations for the users module so
// that a migrator can apply them without the files being shipped alongside
// it.
package usersmigrations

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

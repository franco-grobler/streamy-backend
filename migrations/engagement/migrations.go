// Package engagementmigrations embeds the SQL migrations for the engagement module so
// that a migrator can apply them without the files being shipped alongside
// it.
package engagementmigrations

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

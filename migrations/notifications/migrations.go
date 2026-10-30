// Package notificationsmigrations embeds the SQL migrations for the
// notifications module so that the migrator binary can apply them without the
// files being shipped alongside it.
package notificationsmigrations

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

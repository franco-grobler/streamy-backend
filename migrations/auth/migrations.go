// Package authmigrations embeds the SQL migrations for the auth service so
// that the migrator binary can apply them without the files being shipped
// alongside it.
package authmigrations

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

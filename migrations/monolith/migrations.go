// Package monolithmigrations embeds the monolith overlay: constraints across
// module schemas that only the monolith, with every schema in one database,
// can enforce. They are applied after every module's own migrations.
package monolithmigrations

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

// Package web holds the browser client that is built into the executable.
package web

import (
	"embed"
	"io/fs"
)

//go:embed static
var files embed.FS

// Assets returns the files to serve at the root of the site.
func Assets() (fs.FS, error) {
	return fs.Sub(files, "static")
}

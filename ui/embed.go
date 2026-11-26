// Package ui embeds the browser UI and the vendored noVNC client.
package ui

import (
	"embed"
	"io/fs"
)

//go:embed static
var files embed.FS

// Static returns the files served under /static/ (and the HTML pages).
func Static() fs.FS {
	sub, err := fs.Sub(files, "static")
	if err != nil {
		panic(err)
	}
	return sub
}

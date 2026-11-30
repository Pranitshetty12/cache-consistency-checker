// Package web embeds the built dashboard.
package web

import (
	"embed"
	"io/fs"
)

//go:embed all:dist
var files embed.FS

// Dist is the built dashboard. It holds no index.html until npm run build has run.
func Dist() fs.FS {
	d, err := fs.Sub(files, "dist")
	if err != nil {
		panic(err)
	}
	return d
}

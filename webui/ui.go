// Package webui contains the browser application served by lanparcel.
package webui

import (
	"embed"
	"io/fs"
)

//go:embed static/*
var assets embed.FS

// FS returns the embedded browser assets with paths relative to the asset root.
func FS() fs.FS {
	ui, err := fs.Sub(assets, "static")
	if err != nil {
		panic(err) // The embedded directory is part of this package at build time.
	}
	return ui
}

// Package web holds the pages, built into the binary.
package web

import "embed"

//go:embed static
var Static embed.FS

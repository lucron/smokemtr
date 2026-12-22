// Package web holds the UI's templates and static files.
package web

import "embed"

// Files is compiled into the binary. In development, SMOKEMTR_WEB_DIR serves
// this directory from disk instead (see internal/web).
//
//go:embed templates static
var Files embed.FS

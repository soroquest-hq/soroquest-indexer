// Package migrations embeds the SQL migration files into the compiled
// binary, so running them never depends on the source tree (or this
// directory) being present at runtime — notably inside the Docker image,
// which only ships the built binary.
package migrations

import "embed"

//go:embed *.up.sql
var FS embed.FS

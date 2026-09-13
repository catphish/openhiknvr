package web

import "embed"

// embeddedWeb holds the browser UI. During development set web_dir in the
// config to serve the same directory from disk so edits show up on reload.
//
//go:embed static
var embeddedWeb embed.FS

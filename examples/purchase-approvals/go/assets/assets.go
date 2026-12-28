// Package assets holds the style sheet and script of the requests page.
package assets

import "embed"

//go:embed style.css remember-name.js
var Files embed.FS

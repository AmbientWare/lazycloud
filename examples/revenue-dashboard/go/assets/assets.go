// Package assets holds the style sheet of the dashboard page.
package assets

import "embed"

//go:embed style.css
var Files embed.FS

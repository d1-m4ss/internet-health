// Package web embeds the page. internal/web/index.html is a copy of src/index.html (make sync-web).
package web

import _ "embed"

//go:embed index.html
var Index []byte

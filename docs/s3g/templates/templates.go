// Package templates embeds the default render templates. They live here, not
// in pkg/s3g, because public/render.html fetches them from this folder too.
package templates

import _ "embed"

var (
	//go:embed layout.html
	Layout string
	//go:embed post.html
	Post string
)

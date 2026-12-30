package catalogassets

import "embed"

//go:embed */manifest.yaml */compose.yml.tmpl
var FS embed.FS

// Package station embeds only the Mapper station interface.
package station

import "embed"

//go:embed *.html *.css *.js
var Files embed.FS

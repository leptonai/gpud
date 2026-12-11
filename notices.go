// Package gpud provides the notices distributed with the executable.
package gpud

import "embed"

// Notices contains the project license, attribution, and third-party notices.
//
//go:embed LICENSE NOTICE THIRD-PARTY.txt
var Notices embed.FS

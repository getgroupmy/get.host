// Package gethost holds the files of the repository that GET.host carries inside its binary.
package gethost

import _ "embed"

// Changelog is CHANGELOG.md: what changed in each version.
//
//go:embed CHANGELOG.md
var Changelog string

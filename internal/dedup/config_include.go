package dedup

import (
	"fmt"
	"log"
	"path/filepath"
	"sort"
	"strings"

	"github.com/bmatcuk/doublestar/v4"
)

// globEscaper escapes the characters doublestar treats specially.
//
// A literal backslash is written as the character class [\\], not as \\:
// doublestar takes a shortcut for path components without wildcards, and that
// shortcut unescapes \* \? \[ \] \{ \} but leaves \\ as two backslashes, so
// the pattern would never match its file.
var globEscaper = strings.NewReplacer(
	`\`, `[\\]`,
	`*`, `\*`,
	`?`, `\?`,
	`[`, `\[`,
	`]`, `\]`,
	`{`, `\{`,
	`}`, `\}`,
)

// EscapeGlob returns an includes pattern that matches exactly the given path.
func EscapeGlob(path string) string {
	return globEscaper.Replace(path)
}

// matchInclude returns the sorted paths matching one includes entry of the
// config file realPath. Relative patterns are resolved against that file's
// directory, whose own name is taken literally. An entry that matches nothing
// is valid (a wildcard over an empty folder), so it only logs a warning.
func matchInclude(realPath, entry string) ([]string, error) {
	pattern := resolveRelative(EscapeGlob(filepath.Dir(realPath)), entry)
	matches, err := doublestar.FilepathGlob(pattern)
	if err != nil {
		return nil, fmt.Errorf("expand include pattern %q in %s: %w", pattern, realPath, err)
	}
	if len(matches) == 0 {
		// Not %q: that would double the backslashes of an escaped entry.
		log.Printf("warning: includes entry '%s' in %s matches no files", entry, realPath)
	}
	sort.Strings(matches)
	return matches, nil
}

// SPDX-License-Identifier: AGPL-3.0-or-later

package artifact

import (
	"path/filepath"
	"strings"
)

// RewriteLinks replaces references to oldRelPath/oldSlug with newRelPath/newSlug
// throughout raw markdown file content (both YAML frontmatter and body).
// Handles full project-relative paths (lifecycle/...), lifecycle-relative paths
// (stage/...), extensionless references, and wiki-link references ([[stem]]).
func RewriteLinks(raw []byte, oldRelPath, newRelPath, oldSlug, newSlug string) []byte {
	s := string(raw)

	oldSlash := filepath.ToSlash(oldRelPath)
	newSlash := filepath.ToSlash(newRelPath)

	// Replace exact full relative paths (with and without .md extension).
	oldNoExt := strings.TrimSuffix(oldSlash, ".md")
	newNoExt := strings.TrimSuffix(newSlash, ".md")
	s = strings.ReplaceAll(s, oldSlash, newSlash)
	s = strings.ReplaceAll(s, oldNoExt, newNoExt)

	// Also replace lifecycle-relative references (e.g. "ideas/foo.md" → "requirements/foo.md").
	if strings.HasPrefix(oldSlash, "lifecycle/") && strings.HasPrefix(newSlash, "lifecycle/") {
		oldShort := strings.TrimPrefix(oldSlash, "lifecycle/")
		newShort := strings.TrimPrefix(newSlash, "lifecycle/")
		oldShortNoExt := strings.TrimSuffix(oldShort, ".md")
		newShortNoExt := strings.TrimSuffix(newShort, ".md")
		if oldShort != newShort {
			s = strings.ReplaceAll(s, oldShort, newShort)
			s = strings.ReplaceAll(s, oldShortNoExt, newShortNoExt)
		}
	}

	// Replace wiki-link style stem references: [[old-stem ...]] → [[new-stem ...]]
	oldBase := filepath.Base(oldNoExt)
	newBase := filepath.Base(newNoExt)
	if oldBase != newBase {
		s = strings.ReplaceAll(s, "[["+oldBase, "[["+newBase)
		s = strings.ReplaceAll(s, oldBase+"|", newBase+"|")
		s = strings.ReplaceAll(s, oldBase+"]]", newBase+"]]")
	}

	_ = oldSlug
	_ = newSlug
	return []byte(s)
}

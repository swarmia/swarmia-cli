package snapshot

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/swarmia/swarmia-cli/internal/attribution"
	"github.com/swarmia/swarmia-cli/internal/gitrepo"
)

// EditID identifies a call of an edit tool in the store, by its file and its tool use
// id. The desktop app of Grok Build gives a write the id of the read before it.
func EditID(file, useID string) string {
	if file != "" {
		file = gitrepo.ResolveExisting(filepath.Clean(file))
	}
	sum := sha256.Sum256([]byte(file))
	return "edit-" + hex.EncodeToString(sum[:8]) + "-" + useID
}

// BeforeEdit saves a file's content until the tool call identified by id, which
// edits it, has finished (see Load). Files outside a worktree are ignored.
func (s Store) BeforeEdit(id, path string) error {
	root, rel, ok := inWorktree(path)
	if !ok {
		return nil
	}
	if _, err := os.Lstat(filepath.Join(root, filepath.FromSlash(rel))); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err // entry would take it for a file that doesn't exist
	}
	e, _ := s.entry(root, rel, Entry{})
	return s.Save(id, Pending{root: {Files: map[string]Entry{rel: e}}})
}

// Edited finds what a tool call changed in a file, from its content before (pre, nil
// if there is none); edit gives the content after. root is "" outside a worktree.
func (s Store) Edited(pre Pending, path string, edit func(before string) (after string, err error)) (root string, c Change, err error) {
	root, rel, ok := inWorktree(path)
	if !ok {
		return "", Change{}, nil
	}
	c.Path = rel
	e, ok := pre[root].Files[rel]
	if !ok || !e.Deleted && e.Blob == "" {
		return root, c, errMissingBlob
	}
	before := ""
	if !e.Deleted {
		data, err := os.ReadFile(s.blobPath(e.Blob))
		if err != nil {
			return root, c, errMissingBlob
		}
		before = string(data)
	}
	after, err := edit(before)
	if err != nil {
		return root, c, err
	}
	if len(after) > maxFileSize || isBinary([]byte(after)) {
		return root, c, errSkippedFile
	}
	if strings.Contains(before, "\r\n") != strings.Contains(after, "\r\n") {
		// Only the line endings differ in the other lines.
		before, after = strings.ReplaceAll(before, "\r\n", "\n"), strings.ReplaceAll(after, "\r\n", "\n")
	}
	c.Hunks = attribution.DiffHunks(before, after)
	return root, c, nil
}

// ReadFile reads a file, unless it is one entry skips: too large, or not a regular file.
func ReadFile(path string) (string, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if !fi.Mode().IsRegular() || fi.Size() > maxFileSize {
		return "", errSkippedFile
	}
	data, err := os.ReadFile(path)
	return string(data), err
}

var errSkippedFile = errors.New("the file is too large, or not a regular file")

// inWorktree finds the worktree a file is in, and its slash-separated path there.
func inWorktree(path string) (root, rel string, ok bool) {
	if !filepath.IsAbs(path) {
		return "", "", false
	}
	path = gitrepo.ResolveExisting(filepath.Clean(path))
	repo, err := gitrepo.Find(filepath.Dir(path))
	if err != nil {
		return "", "", false
	}
	return attribution.Within(repo.Root)(path)
}

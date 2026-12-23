package snapshot

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/swarmia/swarmia-cli/internal/attribution"
	"github.com/swarmia/swarmia-cli/internal/fslock"
	"github.com/swarmia/swarmia-cli/internal/gitrepo"
)

// EditID identifies a call of an edit tool in the store, by its file and its tool use
// id. The desktop app of Grok Build gives a write the id of the read before it.
func EditID(file, useID string) string {
	return editPrefix(file) + useID
}

func editPrefix(file string) string {
	if file != "" {
		file = gitrepo.ResolveExisting(filepath.Clean(file))
	}
	sum := sha256.Sum256([]byte(file))
	return "edit-" + hex.EncodeToString(sum[:8]) + "-"
}

// LockEdits serializes what hooks do with files saved before edits.
func (s Store) LockEdits() (unlock func()) {
	f, err := os.OpenFile(filepath.Join(s.Dir, "edits.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return func() {}
	}
	release, err := fslock.Lock(f)
	if err != nil {
		f.Close()
		return func() {}
	}
	return func() { release(); f.Close() }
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
// if there is none); edit gives the content after, and whether it is the file's own
// rather than worked out. root is "" outside a worktree.
func (s Store) Edited(pre Pending, path string, edit func(before string) (after string, read bool, err error)) (root string, c Change, err error) {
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
	after, read, err := edit(before)
	if err != nil {
		return root, c, err
	}
	if len(after) > maxFileSize || isBinary([]byte(after)) {
		return root, c, errSkippedFile
	}
	s.advanceEdits(path, root, rel, e.Blob, after, read)
	// The two may have different line endings.
	before, after = strings.ReplaceAll(before, "\r\n", "\n"), strings.ReplaceAll(after, "\r\n", "\n")
	c.Hunks = attribution.DiffHunks(before, after)
	if read { // a formatter may have changed the file too
		c.Hunks = attribution.AuthoredOnly(c.Hunks, after, before)
	}
	c.Left = attribution.Left(c.Hunks, after)
	return root, c, nil
}

// advanceEdits makes after the content before the other unfinished calls that edit the
// file, so they don't count the change that led to it again. If it wasn't read from the
// file, it lacks others' changes, so only calls that started from the same blob get it.
func (s Store) advanceEdits(path, root, rel, blob, after string, read bool) {
	dir := filepath.Join(s.Dir, "pending")
	entries, _ := os.ReadDir(dir)
	for _, de := range entries {
		id, ok := strings.CutSuffix(de.Name(), pendingSuffix)
		if !ok || !strings.HasPrefix(id, editPrefix(path)) {
			continue
		}
		var p Pending
		fi, serr := de.Info()
		data, err := os.ReadFile(filepath.Join(dir, de.Name()))
		if serr != nil || err != nil || json.Unmarshal(data, &p) != nil {
			continue
		}
		e, ok := p[root].Files[rel]
		name := blobName([]byte(after))
		if !ok || e.Blob == name || !read && e.Blob != blob {
			continue
		}
		if writeAtomic(s.blobPath(name), []byte(after)) != nil {
			continue
		}
		p[root].Files[rel] = Entry{Size: int64(len(after)), Blob: name}
		if s.Save(id, p) == nil {
			os.Chtimes(s.pendingPath(id), fi.ModTime(), fi.ModTime()) // Prune goes by when the call started
		}
	}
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

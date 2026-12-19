// Package settings reads and saves the files that say which jobs the owner
// wants: the scoring profile, the word lists and the alert line (issue #76).
// It knows nothing about jobs: what a change would do is in internal/match.
//
//	file.go        one file, saved in one step, with its old versions
//	alert_line.go  the two alert thresholds inside the text of config.yaml
//	diff.go        what changed between two texts, line by line
package settings

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"
)

// keptVersions is how many old versions of a file are kept.
const keptVersions = 20

// versionNameLayout is the file name of an old version: the UTC time of the
// save that replaced it. The names sort by time.
const versionNameLayout = "20060102T150405.000Z"

var (
	// ErrChangedMeanwhile means the file is no longer the one the edit
	// started from. Nothing was saved.
	ErrChangedMeanwhile = errors.New("the file changed in the meantime")
	// ErrUnknownVersion means there is no old version with that name.
	ErrUnknownVersion = errors.New("unknown version")
)

// File is one file that the owner changes on the page. Use one File per path:
// its lock keeps two saves of the same process apart.
type File struct {
	path        string
	versionsDir string // one folder per file

	mu sync.Mutex // held during a save
}

// NewFile returns the file at path. Its old versions are copies in
// versionsDir, which the first save creates.
func NewFile(path, versionsDir string) *File {
	return &File{path: path, versionsDir: versionsDir}
}

// Content is what a file holds at one moment.
type Content struct {
	Text        string
	Fingerprint string // differs when the text differs; a missing file has its own
}

// missingFingerprint is the Fingerprint of a file that does not exist.
const missingFingerprint = "missing"

// Path is where the file is.
func (file *File) Path() string { return file.path }

// Read returns what the file holds now. A missing file is an empty text, no
// error: the first save creates it.
func (file *File) Read() (Content, error) {
	data, err := os.ReadFile(file.path)
	if errors.Is(err, fs.ErrNotExist) {
		return Content{Fingerprint: missingFingerprint}, nil
	}
	if err != nil {
		return Content{}, fmt.Errorf("read %s: %w", file.path, err)
	}
	sum := sha256.Sum256(data)
	return Content{Text: string(data), Fingerprint: hex.EncodeToString(sum[:])}, nil
}

// Save replaces the file by text, at now, if it is still the one with the
// fingerprint editedFrom; else it is ErrChangedMeanwhile. The text it
// replaces becomes the newest old version. The same text again changes
// nothing and is no error, so a second click on "Save" is harmless.
//
// A reader in another process sees the old file or the new one, never a part.
func (file *File) Save(text, editedFrom string, now time.Time) error {
	file.mu.Lock()
	defer file.mu.Unlock()

	current, err := file.Read()
	if err != nil {
		return err
	}
	isMissing := current.Fingerprint == missingFingerprint
	if !isMissing && current.Text == text {
		return nil
	}
	if current.Fingerprint != editedFrom {
		return fmt.Errorf("save %s: %w", file.path, ErrChangedMeanwhile)
	}

	// The copy first: without it the old text would be lost.
	if !isMissing {
		if err := file.keepVersion(current.Text, now); err != nil {
			return fmt.Errorf("save %s: keep the old version: %w", file.path, err)
		}
	}
	if err := replaceFile(file.path, text); err != nil {
		return fmt.Errorf("save %s: %w", file.path, err)
	}
	// Last: the save has worked, also when an old copy cannot be deleted.
	return file.deleteOldVersions()
}

// Versions returns the names of the old versions, the newest first.
func (file *File) Versions() ([]string, error) {
	entries, err := os.ReadDir(file.versionsDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil // nothing was saved yet
	}
	if err != nil {
		return nil, fmt.Errorf("list old versions: %w", err)
	}
	var names []string
	for _, entry := range entries {
		if _, err := VersionTime(entry.Name()); err == nil && entry.Type().IsRegular() {
			names = append(names, entry.Name())
		}
	}
	slices.Sort(names)
	slices.Reverse(names)
	return names, nil
}

// ReadVersion returns the text of one old version. A name that Versions does
// not return is ErrUnknownVersion, so no name leads to another file.
func (file *File) ReadVersion(name string) (string, error) {
	names, err := file.Versions()
	if err != nil {
		return "", err
	}
	if !slices.Contains(names, name) {
		return "", ErrUnknownVersion
	}
	data, err := os.ReadFile(filepath.Join(file.versionsDir, name))
	if err != nil {
		return "", fmt.Errorf("read old version: %w", err)
	}
	return string(data), nil
}

// VersionTime is when the version with this name was replaced, in UTC.
func VersionTime(name string) (time.Time, error) {
	return time.Parse(versionNameLayout, name)
}

// keepVersion stores text as the version of now. It is always the newest one:
// when a version of now or later exists (two saves in the same millisecond, or
// a clock that was set back), it takes the first name after that.
func (file *File) keepVersion(text string, now time.Time) error {
	if err := os.MkdirAll(file.versionsDir, 0o700); err != nil {
		return err
	}
	names, err := file.Versions()
	if err != nil {
		return err
	}
	name := now.UTC().Format(versionNameLayout)
	if len(names) > 0 && name <= names[0] {
		newest, err := VersionTime(names[0])
		if err != nil {
			return err
		}
		name = newest.Add(time.Millisecond).Format(versionNameLayout)
	}
	return replaceFile(filepath.Join(file.versionsDir, name), text)
}

// deleteOldVersions keeps the newest keptVersions versions.
func (file *File) deleteOldVersions() error {
	names, err := file.Versions()
	if err != nil {
		return err
	}
	for _, name := range names[min(len(names), keptVersions):] {
		if err := os.Remove(filepath.Join(file.versionsDir, name)); err != nil {
			return fmt.Errorf("delete old version: %w", err)
		}
	}
	return nil
}

// replaceFile writes text to a new file next to path and renames it to path:
// one step for every reader. The permissions stay; a new file is private.
func replaceFile(path, text string) error {
	if target, err := filepath.EvalSymlinks(path); err == nil {
		path = target // replace the file, not the link to it
	}
	permissions := fs.FileMode(0o600)
	if info, err := os.Stat(path); err == nil {
		permissions = info.Mode().Perm()
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}

	newFile, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".new-*")
	if err != nil {
		return err
	}
	defer os.Remove(newFile.Name()) // does nothing after the rename
	_, writeErr := newFile.WriteString(text)
	// Sync: after a power cut the new name must not lead to an empty file.
	if err := errors.Join(writeErr, newFile.Chmod(permissions), newFile.Sync(), newFile.Close()); err != nil {
		return err
	}
	return os.Rename(newFile.Name(), path)
}

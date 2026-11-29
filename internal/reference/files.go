package reference

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"

	"noto/internal/store"
)

var (
	// ErrFileExists indicates an upload would replace an existing file without confirmation.
	ErrFileExists = errors.New("reference: file already exists")
)

// FileInfo describes one regular file in a profile's files directory.
type FileInfo struct {
	Path   string
	Status string
}

// ListFiles returns regular files in deterministic profile-relative path order.
func (s *Service) ListFiles(parent context.Context) ([]FileInfo, error) {
	ctx, done, err := s.operationContext(parent)
	if err != nil {
		return nil, err
	}
	defer done()

	entries, err := s.enumerateAll(ctx)
	if err != nil {
		return nil, err
	}
	catalog, err := s.opts.Repo.List(ctx, s.opts.ProfileID)
	if err != nil {
		return nil, err
	}
	byPath := make(map[string]store.ReferenceFile, len(catalog))
	for _, file := range catalog {
		byPath[file.RelativePath] = file
	}
	files := make([]FileInfo, 0, len(entries))
	for _, entry := range entries {
		status := "unindexed"
		if !supportedPath(entry.path) {
			status = "unsupported"
		} else if file, ok := byPath[entry.path]; ok {
			status = string(file.Status)
		}
		files = append(files, FileInfo{Path: entry.path, Status: status})
	}
	return files, nil
}

// ImportFile writes one supported document without exposing a partial destination.
// Existing paths are replaced only when replace is true.
func (s *Service) ImportFile(parent context.Context, relativePath string, source io.Reader, replace bool) error {
	if source == nil || !safeFilePath(relativePath) {
		return ErrUnsafePath
	}
	if !supportedPath(relativePath) {
		return ErrUnsupported
	}
	ctx, done, err := s.operationContext(parent)
	if err != nil {
		return err
	}
	defer done()

	staged, err := os.CreateTemp("", "noto-profile-import-*")
	if err != nil {
		return fmt.Errorf("reference: create upload staging file: %w", err)
	}
	defer func() { _ = os.Remove(staged.Name()) }()
	written, err := io.Copy(staged, io.LimitReader(contextReader{ctx: ctx, reader: source}, MaxFileBytes+1))
	if err != nil {
		return fmt.Errorf("reference: read imported file: %w", err)
	}
	if written > MaxFileBytes {
		return ErrTooLarge
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, err := staged.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("reference: rewind upload staging file: %w", err)
	}

	s.cancelScans()
	s.scanMu.Lock()
	defer s.scanMu.Unlock()
	s.cancelScans()
	if err := ctx.Err(); err != nil {
		return err
	}

	if err := s.ensureParentDirectories(relativePath); err != nil {
		return err
	}
	if info, err := s.root.Lstat(relativePath); err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return ErrUnsafePath
		}
		if !replace {
			return ErrFileExists
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("reference: inspect import destination: %w", err)
	}

	tempID, err := newFileID()
	if err != nil {
		return err
	}
	tempPath := path.Join(path.Dir(relativePath), ".noto-import-"+tempID)
	if path.Dir(relativePath) == "." {
		tempPath = ".noto-import-" + tempID
	}
	temp, err := s.root.OpenFile(tempPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("reference: create import temporary file: %w", err)
	}
	defer func() { _ = s.root.Remove(tempPath) }()
	copied, copyErr := io.Copy(temp, staged)
	if copyErr != nil {
		_ = temp.Close()
		return fmt.Errorf("reference: stage imported file: %w", copyErr)
	}
	if copied != written {
		_ = temp.Close()
		return errors.New("reference: staged upload size changed")
	}
	if err := ctx.Err(); err != nil {
		_ = temp.Close()
		return err
	}
	if err := temp.Sync(); err != nil {
		_ = temp.Close()
		return fmt.Errorf("reference: sync imported file: %w", err)
	}
	if err := temp.Close(); err != nil {
		return fmt.Errorf("reference: close imported file: %w", err)
	}
	if replace {
		err = s.root.Rename(tempPath, relativePath)
	} else {
		err = publishNoReplace(s.root, tempPath, relativePath)
	}
	if err != nil {
		if errors.Is(err, os.ErrExist) && !replace {
			return ErrFileExists
		}
		return fmt.Errorf("reference: publish imported file: %w", err)
	}
	s.clearActivePath(relativePath)
	_ = s.opts.Repo.DeletePath(ctx, s.opts.ProfileID, relativePath)
	return nil
}

// DeleteFile removes a profile-local source and its indexed description.
func (s *Service) DeleteFile(parent context.Context, relativePath string) error {
	if !safeFilePath(relativePath) {
		return ErrUnsafePath
	}
	ctx, done, err := s.operationContext(parent)
	if err != nil {
		return err
	}
	defer done()
	if err := ctx.Err(); err != nil {
		return err
	}
	s.cancelScans()
	s.scanMu.Lock()
	defer s.scanMu.Unlock()
	s.cancelScans()
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := s.checkPathParents(relativePath); err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		s.clearActivePath(relativePath)
		return s.opts.Repo.DeletePath(ctx, s.opts.ProfileID, relativePath)
	}
	if info, err := s.root.Lstat(relativePath); err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return ErrUnsafePath
		}
		if err := s.root.Remove(relativePath); err != nil {
			return fmt.Errorf("reference: remove source file: %w", err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("reference: inspect source file: %w", err)
	}
	s.clearActivePath(relativePath)
	return s.opts.Repo.DeletePath(ctx, s.opts.ProfileID, relativePath)
}

func (s *Service) clearActivePath(relativePath string) {
	for id, attachment := range s.active {
		if attachment.RelativePath == relativePath {
			delete(s.active, id)
		}
	}
}

type contextReader struct {
	ctx    context.Context
	reader io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.reader.Read(p)
}

func publishNoReplace(root *os.Root, tempPath, destination string) error {
	return publishNoReplaceWithLink(root, tempPath, destination, root.Link)
}

func publishNoReplaceWithLink(root *os.Root, tempPath, destination string, link func(string, string) error) error {
	if err := link(tempPath, destination); err == nil {
		_ = root.Remove(tempPath)
		return nil
	} else if errors.Is(err, os.ErrExist) {
		return ErrFileExists
	}

	target, err := root.OpenFile(destination, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, os.ErrExist) {
		return ErrFileExists
	}
	if err != nil {
		return fmt.Errorf("reference: create import destination: %w", err)
	}
	removePartial := true
	defer func() {
		if removePartial {
			_ = root.Remove(destination)
		}
	}()
	source, err := root.Open(tempPath)
	if err != nil {
		_ = target.Close()
		return fmt.Errorf("reference: open staged file: %w", err)
	}
	_, copyErr := io.Copy(target, source)
	closeSourceErr := source.Close()
	if copyErr != nil {
		_ = target.Close()
		return fmt.Errorf("reference: publish imported file: %w", copyErr)
	}
	if closeSourceErr != nil {
		_ = target.Close()
		return fmt.Errorf("reference: close staged file: %w", closeSourceErr)
	}
	if err := target.Sync(); err != nil {
		_ = target.Close()
		return fmt.Errorf("reference: sync imported file: %w", err)
	}
	if err := target.Close(); err != nil {
		return fmt.Errorf("reference: close imported file: %w", err)
	}
	removePartial = false
	_ = root.Remove(tempPath)
	return nil
}

func safeFilePath(name string) bool {
	return strings.TrimSpace(name) != "" && !strings.Contains(name, "\\") && !strings.ContainsRune(name, '\x00') && !path.IsAbs(name) &&
		filepath.IsLocal(filepath.FromSlash(name)) && path.Clean(name) == name && name != "."
}

func (s *Service) checkPathParents(name string) error {
	parts := strings.Split(name, "/")
	for i := range parts[:len(parts)-1] {
		parent := path.Join(parts[:i+1]...)
		info, err := s.root.Lstat(parent)
		if err != nil {
			return fmt.Errorf("reference: inspect source directory: %w", err)
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return ErrUnsafePath
		}
	}
	return nil
}

func (s *Service) ensureParentDirectories(name string) error {
	parts := strings.Split(name, "/")
	for i := range parts[:len(parts)-1] {
		parent := path.Join(parts[:i+1]...)
		info, err := s.root.Lstat(parent)
		if errors.Is(err, os.ErrNotExist) {
			if err := s.root.Mkdir(parent, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
				return fmt.Errorf("reference: create import directory: %w", err)
			}
			info, err = s.root.Lstat(parent)
		}
		if err != nil {
			return fmt.Errorf("reference: inspect import directory: %w", err)
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return ErrUnsafePath
		}
	}
	return nil
}

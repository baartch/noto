package reference

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"noto/internal/store"
)

func newFilesTestService(t *testing.T, reader func(context.Context, *os.Root, string) (Document, error)) (*Service, *store.ReferenceFileRepo, string) {
	t.Helper()
	root := t.TempDir()
	db, err := store.OpenForTesting(filepath.Join(t.TempDir(), "profile.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	repo := store.NewReferenceFileRepo(db)
	service, err := NewService(Options{Root: root, ProfileID: "profile", Repo: repo, Reader: reader})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = service.Close() })
	return service, repo, root
}

func TestListFilesIncludesNestedUnsupportedAndIndexStatuses(t *testing.T) {
	service, repo, root := newFilesTestService(t, nil)
	for name, content := range map[string]string{
		"nested/ready.md":     "ready source",
		"pending.txt":         "pending source",
		"failed.pdf":          "not a valid pdf",
		"image.png":           "unsupported source",
		"no-catalog-entry.md": "not indexed yet",
	} {
		filename := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(filename), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filename, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, file := range []store.ReferenceFile{
		{ID: "ready", ProfileID: "profile", RelativePath: "nested/ready.md", Status: store.ReferenceFileReady},
		{ID: "pending", ProfileID: "profile", RelativePath: "pending.txt", Status: store.ReferenceFilePending},
		{ID: "failed", ProfileID: "profile", RelativePath: "failed.pdf", Status: store.ReferenceFileFailed},
	} {
		if err := repo.Upsert(context.Background(), file); err != nil {
			t.Fatal(err)
		}
	}
	files, err := service.ListFiles(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := []FileInfo{
		{Path: "failed.pdf", Status: string(store.ReferenceFileFailed)},
		{Path: "image.png", Status: "unsupported"},
		{Path: "nested/ready.md", Status: string(store.ReferenceFileReady)},
		{Path: "no-catalog-entry.md", Status: "unindexed"},
		{Path: "pending.txt", Status: string(store.ReferenceFilePending)},
	}
	if !reflect.DeepEqual(files, want) {
		t.Fatalf("ListFiles() = %#v, want %#v", files, want)
	}
}

func TestImportFileRejectsUnsafeDuplicateAndOversizedFilesAndReplacesExplicitly(t *testing.T) {
	service, _, root := newFilesTestService(t, nil)
	if err := service.ImportFile(context.Background(), "nested/guide.md", strings.NewReader("original"), false); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name string
		path string
		data io.Reader
		want error
	}{
		{name: "traversal", path: "../escape.md", data: strings.NewReader("bad"), want: ErrUnsafePath},
		{name: "unsupported", path: "nested/image.png", data: strings.NewReader("bad"), want: ErrUnsupported},
		{name: "too large", path: "nested/large.md", data: bytes.NewReader(make([]byte, MaxFileBytes+1)), want: ErrTooLarge},
		{name: "duplicate", path: "nested/guide.md", data: strings.NewReader("replacement"), want: ErrFileExists},
	} {
		t.Run(test.name, func(t *testing.T) {
			if err := service.ImportFile(context.Background(), test.path, test.data, false); !errors.Is(err, test.want) {
				t.Fatalf("ImportFile() error = %v, want %v", err, test.want)
			}
		})
	}
	body, err := os.ReadFile(filepath.Join(root, "nested/guide.md"))
	if err != nil || string(body) != "original" {
		t.Fatalf("duplicate changed existing source to %q, %v", body, err)
	}
	if err := service.ImportFile(context.Background(), "nested/guide.md", strings.NewReader("replacement"), true); err != nil {
		t.Fatal(err)
	}
	body, err = os.ReadFile(filepath.Join(root, "nested/guide.md"))
	if err != nil || string(body) != "replacement" {
		t.Fatalf("replacement source = %q, %v", body, err)
	}
}

func TestImportFilePreservesSourceWhenReaderFailsAndRejectsSymlinks(t *testing.T) {
	service, _, root := newFilesTestService(t, nil)
	if err := service.ImportFile(context.Background(), "guide.md", strings.NewReader("original"), false); err != nil {
		t.Fatal(err)
	}
	if err := service.ImportFile(context.Background(), "guide.md", errorReader{}, true); err == nil {
		t.Fatal("ImportFile() succeeded with failing reader")
	}
	body, err := os.ReadFile(filepath.Join(root, "guide.md"))
	if err != nil || string(body) != "original" {
		t.Fatalf("failed replacement changed source to %q, %v", body, err)
	}
	outside := filepath.Join(t.TempDir(), "outside.md")
	if err := os.WriteFile(outside, []byte("outside"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "link.md")); err != nil {
		t.Fatal(err)
	}
	if err := service.ImportFile(context.Background(), "link.md", strings.NewReader("inside"), true); !errors.Is(err, ErrUnsafePath) {
		t.Fatalf("symlink replacement error = %v, want %v", err, ErrUnsafePath)
	}
	outsideDir := t.TempDir()
	if err := os.Symlink(outsideDir, filepath.Join(root, "linked-dir")); err != nil {
		t.Fatal(err)
	}
	if err := service.ImportFile(context.Background(), "linked-dir/escape.md", strings.NewReader("inside"), false); !errors.Is(err, ErrUnsafePath) {
		t.Fatalf("symlink directory import error = %v, want %v", err, ErrUnsafePath)
	}
	body, err = os.ReadFile(outside)
	if err != nil || string(body) != "outside" {
		t.Fatalf("symlink target changed to %q, %v", body, err)
	}
}

func TestDeleteFileRemovesSourceCatalogAndActiveAttachment(t *testing.T) {
	service, repo, root := newFilesTestService(t, nil)
	filename := filepath.Join(root, "guide.md")
	if err := os.WriteFile(filename, []byte("source"), 0o600); err != nil {
		t.Fatal(err)
	}
	indexedAt := time.Now()
	if err := repo.Upsert(context.Background(), store.ReferenceFile{ID: "guide", ProfileID: "profile", RelativePath: "guide.md", Status: store.ReferenceFileReady, IndexedAt: &indexedAt}); err != nil {
		t.Fatal(err)
	}
	service.active["guide"] = Attachment{ID: "guide", RelativePath: "guide.md", Text: "source"}
	if err := service.DeleteFile(context.Background(), "guide.md"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filename); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("source still exists: %v", err)
	}
	files, err := repo.List(context.Background(), "profile")
	if err != nil || len(files) != 0 {
		t.Fatalf("catalog after deletion = %#v, %v", files, err)
	}
	if len(service.active) != 0 {
		t.Fatalf("active attachments after deletion = %#v", service.active)
	}
}

func TestDeleteAndReplaceCancelScanAndDoNotLeaveStaleCatalog(t *testing.T) {
	for _, replace := range []bool{false, true} {
		t.Run(map[bool]string{false: "delete", true: "replace"}[replace], func(t *testing.T) {
			entered := make(chan struct{})
			release := make(chan struct{})
			reader := func(ctx context.Context, root *os.Root, name string) (Document, error) {
				close(entered)
				select {
				case <-ctx.Done():
					return Document{}, ctx.Err()
				case <-release:
				}
				return Read(ctx, root, name)
			}
			service, repo, root := newFilesTestService(t, reader)
			filename := filepath.Join(root, "guide.md")
			if err := os.WriteFile(filename, []byte("original"), 0o600); err != nil {
				t.Fatal(err)
			}
			service.active["guide"] = Attachment{ID: "guide", RelativePath: "guide.md", Text: "original"}
			scanDone := make(chan error, 1)
			go func() { _, err := service.Scan(context.Background()); scanDone <- err }()
			<-entered
			operationDone := make(chan error, 1)
			go func() {
				if replace {
					operationDone <- service.ImportFile(context.Background(), "guide.md", strings.NewReader("replacement"), true)
				} else {
					operationDone <- service.DeleteFile(context.Background(), "guide.md")
				}
			}()
			select {
			case err := <-operationDone:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(500 * time.Millisecond):
				close(release)
				<-scanDone
				<-operationDone
				t.Fatal("file mutation did not cancel the active scan")
			}
			if scanErr := <-scanDone; scanErr != nil && !errors.Is(scanErr, context.Canceled) {
				t.Fatalf("scan error = %v, want nil or canceled", scanErr)
			}
			files, err := repo.List(context.Background(), "profile")
			if err != nil {
				t.Fatal(err)
			}
			if replace {
				body, err := os.ReadFile(filename)
				if err != nil || string(body) != "replacement" {
					t.Fatalf("replacement content = %q, %v", body, err)
				}
				if len(files) != 0 {
					t.Fatalf("replacement retained stale indexed catalog: %#v", files)
				}
				if len(service.active) != 0 {
					t.Fatalf("replacement retained active attachment: %#v", service.active)
				}
			} else if len(files) != 0 {
				t.Fatalf("deletion retained catalog: %#v", files)
			}
		})
	}
}

func TestImportFileDoesNotHoldScanLockWhileReadingUpload(t *testing.T) {
	upload := &blockingUploadReader{started: make(chan struct{}), release: make(chan struct{}), source: strings.NewReader("content")}
	service, _, _ := newFilesTestService(t, nil)
	importDone := make(chan error, 1)
	go func() { importDone <- service.ImportFile(context.Background(), "slow.md", upload, false) }()
	<-upload.started
	scanDone := make(chan error, 1)
	go func() { _, err := service.Scan(context.Background()); scanDone <- err }()
	select {
	case err := <-scanDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(500 * time.Millisecond):
		close(upload.release)
		<-importDone
		<-scanDone
		t.Fatal("Scan waited for a stalled upload reader")
	}
	close(upload.release)
	if err := <-importDone; err != nil {
		t.Fatal(err)
	}
}

func TestPublishNoReplaceFallsBackWhenHardLinksAreUnavailable(t *testing.T) {
	rootPath := t.TempDir()
	root, err := os.OpenRoot(rootPath)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if err := os.WriteFile(filepath.Join(rootPath, "temp"), []byte("upload"), 0o600); err != nil {
		t.Fatal(err)
	}
	linkUnsupported := func(string, string) error { return errors.New("hard links are unavailable") }
	if err := publishNoReplaceWithLink(root, "temp", "target.md", linkUnsupported); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(filepath.Join(rootPath, "target.md"))
	if err != nil || string(body) != "upload" {
		t.Fatalf("fallback destination = %q, %v", body, err)
	}
	if err := os.WriteFile(filepath.Join(rootPath, "temp2"), []byte("another"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := publishNoReplaceWithLink(root, "temp2", "target.md", linkUnsupported); !errors.Is(err, ErrFileExists) {
		t.Fatalf("existing target error = %v, want %v", err, ErrFileExists)
	}
}

type blockingUploadReader struct {
	started chan struct{}
	release chan struct{}
	source  io.Reader
	once    sync.Once
}

func (r *blockingUploadReader) Read(p []byte) (int, error) {
	r.once.Do(func() { close(r.started); <-r.release })
	return r.source.Read(p)
}

func TestListFilesDoesNotWaitForIndexingScan(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	reader := func(ctx context.Context, root *os.Root, name string) (Document, error) {
		once.Do(func() { close(entered); <-release })
		return Read(ctx, root, name)
	}
	service, _, root := newFilesTestService(t, reader)
	if err := os.WriteFile(filepath.Join(root, "guide.md"), []byte("source"), 0o600); err != nil {
		t.Fatal(err)
	}
	scanDone := make(chan struct{})
	go func() { _, _ = service.Scan(context.Background()); close(scanDone) }()
	<-entered
	listDone := make(chan error, 1)
	go func() { _, err := service.ListFiles(context.Background()); listDone <- err }()
	select {
	case err := <-listDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(250 * time.Millisecond):
		close(release)
		<-scanDone
		t.Fatal("ListFiles waited for the indexing scan to finish")
	}
	close(release)
	<-scanDone
}

type errorReader struct{}

func (errorReader) Read([]byte) (int, error) { return 0, errors.New("read failed") }

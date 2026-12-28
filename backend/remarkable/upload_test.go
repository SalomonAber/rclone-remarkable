package remarkable

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "github.com/rclone/rclone/backend/local"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config"
	"github.com/rclone/rclone/fs/fserrors"
	"github.com/rclone/rclone/fs/object"
	"github.com/rclone/rclone/fs/rc"
	"github.com/rclone/rclone/vfs"
	"github.com/rclone/rclone/vfs/vfscommon"
)

const uploadDocumentID = "2a9b9220-45d8-49c3-8393-2a1fd8a5a6f7"

func TestPutCreatesValidatedRMDOC(t *testing.T) {
	ctx := context.Background()
	client := &fakeClient{items: map[string]Item{
		"work": {ID: "work", Name: "Work", Kind: ItemDirectory},
	}}
	backend, err := newFs(ctx, "test", "", client, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	content := validRMDOC(t, uploadDocumentID, 1024)
	src := object.NewStaticObjectInfo("Work/Meeting Notes 漢字.rmdoc", time.Now(), int64(len(content)), true, nil, backend)
	uploaded, err := backend.Put(ctx, bytes.NewReader(content), src)
	if err != nil {
		t.Fatal(err)
	}
	got := uploaded.(*Object)
	if got.item.ID != uploadDocumentID || got.item.Name != "Meeting Notes 漢字" || got.item.ParentID != "work" {
		t.Fatalf("uploaded item = %#v", got.item)
	}
	client.mu.Lock()
	defer client.mu.Unlock()
	if len(client.uploads) != 1 || filepath.Base(client.uploads[0].SourcePath) != "Meeting Notes 漢字.rmdoc" {
		t.Fatalf("upload calls = %#v", client.uploads)
	}
}

func TestPutImportsNativeDocuments(t *testing.T) {
	tests := []struct {
		name      string
		remote    string
		content   []byte
		wantLocal string
		wantExt   string
	}{
		{name: "PDF", remote: "Work/Quarterly Report.PDF", content: validPDF(), wantLocal: "Work/Quarterly Report.pdf.rmdoc", wantExt: ".pdf"},
		{name: "EPUB", remote: "Work/An Excellent Book.epub", content: validEPUB(t), wantLocal: "Work/An Excellent Book.epub.rmdoc", wantExt: ".epub"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			client := &fakeClient{items: map[string]Item{
				"work": {ID: "work", Name: "Work", Kind: ItemDirectory},
			}}
			backend, err := newFs(ctx, "test", "", client, t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			src := object.NewStaticObjectInfo(test.remote, time.Now(), int64(len(test.content)), true, nil, backend)
			uploaded, err := backend.Put(ctx, bytes.NewReader(test.content), src)
			if err != nil {
				t.Fatal(err)
			}
			got := uploaded.(*Object)
			if got.Remote() != test.wantLocal || got.item.Name != strings.TrimSuffix(path.Base(test.wantLocal), ".rmdoc") || got.item.ParentID != "work" {
				t.Fatalf("uploaded object = %#v, remote = %q", got.item, got.Remote())
			}
			if got.Size() != -1 {
				t.Fatalf("imported object size = %d, want unknown", got.Size())
			}
			client.mu.Lock()
			defer client.mu.Unlock()
			if len(client.uploads) != 1 || strings.ToLower(filepath.Ext(client.uploads[0].SourcePath)) != test.wantExt {
				t.Fatalf("upload calls = %#v", client.uploads)
			}
		})
	}
}

func TestPutRejectsInvalidNativeDocumentsBeforeUpload(t *testing.T) {
	tests := []struct {
		name    string
		remote  string
		content []byte
	}{
		{name: "invalid PDF", remote: "Broken.pdf", content: []byte("not a pdf")},
		{name: "invalid EPUB", remote: "Broken.epub", content: invalidEPUB(t)},
		{name: "unsupported extension", remote: "Notes.txt", content: []byte("notes")},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			client := &fakeClient{items: map[string]Item{}}
			backend, err := newFs(ctx, "test", "", client, t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			src := object.NewStaticObjectInfo(test.remote, time.Now(), int64(len(test.content)), true, nil, backend)
			if uploaded, err := backend.Put(ctx, bytes.NewReader(test.content), src); err == nil || uploaded != nil {
				t.Fatalf("Put = (%v, %v), want validation error", uploaded, err)
			}
			if len(client.uploads) != 0 {
				t.Fatalf("invalid import reached client: %#v", client.uploads)
			}
			assertUploadTempEmpty(t, backend.uploadTempDir)
		})
	}
}

// An empty destination is the placeholder an application creates before it
// renames its own temporary file over it, so it must not be reported as a
// corrupt document: rclone's empty-file sentinel lets VFS drop the writeback
// without failing the application's close.
func TestPutReportsEmptySourceAsUnuploadable(t *testing.T) {
	for _, remote := range []string{"Empty.pdf", "Empty.epub", "Empty.rmdoc"} {
		t.Run(remote, func(t *testing.T) {
			ctx := context.Background()
			client := &fakeClient{items: map[string]Item{}}
			backend, err := newFs(ctx, "test", "", client, t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			src := object.NewStaticObjectInfo(remote, time.Now(), 0, true, nil, backend)
			uploaded, err := backend.Put(ctx, bytes.NewReader(nil), src)
			if uploaded != nil || !errors.Is(err, fs.ErrorCantUploadEmptyFiles) {
				t.Fatalf("Put = (%v, %v), want fs.ErrorCantUploadEmptyFiles", uploaded, err)
			}
			if fserrors.IsNoRetryError(err) {
				t.Fatalf("Put error = %v, want it left retryable for VFS to recognize", err)
			}
			if len(client.uploads) != 0 {
				t.Fatalf("empty import reached client: %#v", client.uploads)
			}
			assertUploadTempEmpty(t, backend.uploadTempDir)
		})
	}
}

// How a browser saves a download: the payload is written to a temporary name,
// the final name is created empty, and the temporary file is then renamed over
// it. Only the rename produces an importable name, so the import must happen
// after it. That requires a non-zero writeback delay, which keeps the dirty
// cache item on the writeback queue long enough for the rename to relabel it;
// with synchronous writeback the payload is offered under the temporary name,
// refused, and never offered again.
func TestVFSBrowserDownloadImportsAfterRename(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	client := &fakeClient{items: map[string]Item{
		"work": {ID: "work", Name: "Work", Kind: ItemDirectory},
	}}
	backend, err := newFs(ctx, "vfs-browser-download", "", client, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	oldCacheDir := config.GetCacheDir()
	if err := config.SetCacheDir(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := config.SetCacheDir(oldCacheDir); err != nil {
			t.Errorf("restore cache directory: %v", err)
		}
	})

	options := vfscommon.Opt
	options.CacheMode = vfscommon.CacheModeFull
	options.WriteBack = fs.Duration(100 * time.Millisecond)
	options.PollInterval = 0
	mounted := vfs.New(ctx, backend, &options)
	t.Cleanup(func() {
		mounted.WaitForWriters(5 * time.Second)
		if err := mounted.CleanUp(); err != nil {
			t.Errorf("clean up VFS: %v", err)
		}
		mounted.Shutdown()
	})

	content := validPDF()
	download, err := mounted.OpenFile("Work/script.pdf.crdownload", os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := download.Write(content); err != nil {
		t.Fatal(err)
	}
	if err := download.Close(); err != nil {
		t.Fatalf("close download: %v", err)
	}

	placeholder, err := mounted.OpenFile("Work/script.pdf", os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := placeholder.Close(); err != nil {
		t.Fatalf("close placeholder: %v", err)
	}
	if err := mounted.Rename("Work/script.pdf.crdownload", "Work/script.pdf"); err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(10 * time.Second)
	for {
		client.mu.Lock()
		uploads := append([]uploadCall(nil), client.uploads...)
		client.mu.Unlock()
		if len(uploads) == 1 {
			if filepath.Base(uploads[0].SourcePath) != "script.pdf.pdf" {
				t.Fatalf("upload calls = %#v", uploads)
			}
			break
		}
		if len(uploads) > 1 || time.Now().After(deadline) {
			t.Fatalf("upload calls = %#v, want exactly the renamed import", uploads)
		}
		time.Sleep(10 * time.Millisecond)
	}
	// The fake records the upload inside Put, before VFS has finished the
	// writeback and replaced the virtual import name, so a listing taken now
	// can still show it. Wait for the writeback queue to drain first.
	for {
		stats := mounted.Stats()["diskCache"].(rc.Params)
		if stats["uploadsInProgress"] == 0 && stats["uploadsQueued"] == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("VFS writeback did not finish: %v", stats)
		}
		time.Sleep(10 * time.Millisecond)
	}
	assertVFSNames(t, mounted, "Work", "script.pdf.rmdoc")
}

func TestNativeImportChecksCanonicalRMDOCNameForCollision(t *testing.T) {
	ctx := context.Background()
	client := &fakeClient{items: map[string]Item{
		"existing": {ID: "existing", Name: "Report.pdf", Kind: ItemDocument, Version: 1},
	}}
	backend, err := newFs(ctx, "test", "", client, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	content := validPDF()
	src := object.NewStaticObjectInfo("Report.pdf", time.Now(), int64(len(content)), true, nil, backend)
	if uploaded, err := backend.Put(ctx, bytes.NewReader(content), src); !errors.Is(err, errDestinationExists) || uploaded != nil {
		t.Fatalf("collision Put = (%v, %v)", uploaded, err)
	}
	if len(client.uploads) != 0 {
		t.Fatalf("collision invoked upload: %#v", client.uploads)
	}
}

func TestRepeatedImportIsReportedAsAlreadyPublished(t *testing.T) {
	tests := []struct {
		name      string
		remote    string
		canonical string
		content   []byte
	}{
		{name: "PDF", remote: "Work/Report.pdf", canonical: "Work/Report.pdf.rmdoc", content: validPDF()},
		{name: "EPUB", remote: "Work/Book.epub", canonical: "Work/Book.epub.rmdoc", content: validEPUB(t)},
		{name: "RMDOC", remote: "Work/Notes.rmdoc", canonical: "Work/Notes.rmdoc", content: validRMDOC(t, uploadDocumentID, 256)},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			client := &fakeClient{items: map[string]Item{
				"work": {ID: "work", Name: "Work", Kind: ItemDirectory},
			}}
			backend, err := newFs(ctx, "test", "", client, t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			src := object.NewStaticObjectInfo(test.remote, time.Now(), int64(len(test.content)), true, nil, backend)
			first, err := backend.Put(ctx, bytes.NewReader(test.content), src)
			if err != nil {
				t.Fatal(err)
			}
			repeat, err := backend.Put(ctx, bytes.NewReader(test.content), src)
			if err != nil {
				t.Fatalf("repeat import = %v, want the published document", err)
			}
			if repeat.Remote() != test.canonical {
				t.Fatalf("repeat remote = %q, want %q", repeat.Remote(), test.canonical)
			}
			if repeat.(*Object).item.ID != first.(*Object).item.ID {
				t.Fatalf("repeat UUID = %q, want %q", repeat.(*Object).item.ID, first.(*Object).item.ID)
			}
			if repeat.Size() != -1 {
				t.Fatalf("repeat size = %d, want unknown", repeat.Size())
			}
			client.mu.Lock()
			defer client.mu.Unlock()
			if len(client.uploads) != 1 {
				t.Fatalf("upload calls = %#v, want only the first import", client.uploads)
			}
			assertUploadTempEmpty(t, backend.uploadTempDir)
		})
	}
}

func TestRepeatedImportWithDifferentContentIsStillRefused(t *testing.T) {
	tests := []struct {
		name    string
		remote  string
		content []byte
		changed []byte
	}{
		{
			name:    "PDF",
			remote:  "Report.pdf",
			content: validPDF(),
			changed: append(validPDF(), []byte("% revised\n")...),
		},
		{
			name:    "RMDOC",
			remote:  "Notes.rmdoc",
			content: validRMDOC(t, uploadDocumentID, 256),
			changed: validRMDOC(t, "6f1c2e04-9b3f-4c54-8a1e-90b0a2d7c511", 256),
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			client := &fakeClient{items: map[string]Item{}}
			backend, err := newFs(ctx, "test", "", client, t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			src := object.NewStaticObjectInfo(test.remote, time.Now(), int64(len(test.content)), true, nil, backend)
			if _, err := backend.Put(ctx, bytes.NewReader(test.content), src); err != nil {
				t.Fatal(err)
			}
			changedSrc := object.NewStaticObjectInfo(test.remote, time.Now(), int64(len(test.changed)), true, nil, backend)
			uploaded, err := backend.Put(ctx, bytes.NewReader(test.changed), changedSrc)
			if !errors.Is(err, errDestinationExists) || uploaded != nil {
				t.Fatalf("changed repeat = (%v, %v), want a refused destination", uploaded, err)
			}
			client.mu.Lock()
			defer client.mu.Unlock()
			if len(client.uploads) != 1 {
				t.Fatalf("upload calls = %#v, want only the first import", client.uploads)
			}
			assertUploadTempEmpty(t, backend.uploadTempDir)
		})
	}
}

// landedUploadClient commits the document but reports a retryable failure, as
// rmapi does when a response is lost after the server accepted the import.
type landedUploadClient struct {
	Client
	failures int
}

func (c *landedUploadClient) Upload(ctx context.Context, parentID, sourcePath string) (Item, error) {
	item, err := c.Client.Upload(ctx, parentID, sourcePath)
	if err != nil || c.failures == 0 {
		return item, err
	}
	c.failures--
	return Item{}, fserrors.RetryError(errors.New("connection reset by peer"))
}

func TestImportAdoptsDocumentThatLandedDespiteUploadError(t *testing.T) {
	ctx := context.Background()
	fake := &fakeClient{items: map[string]Item{
		"work": {ID: "work", Name: "Work", Kind: ItemDirectory},
	}}
	client := &landedUploadClient{Client: fake, failures: 1}
	backend, err := newFs(ctx, "test", "", client, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	content := validPDF()
	src := object.NewStaticObjectInfo("Work/Report.pdf", time.Now(), int64(len(content)), true, nil, backend)
	uploaded, err := backend.Put(ctx, bytes.NewReader(content), src)
	if err != nil {
		t.Fatalf("Put = %v, want the landed document to be adopted", err)
	}
	if uploaded.Remote() != "Work/Report.pdf.rmdoc" {
		t.Fatalf("adopted remote = %q", uploaded.Remote())
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if len(fake.uploads) != 1 {
		t.Fatalf("upload calls = %#v, want the single landed import", fake.uploads)
	}
	if uploaded.(*Object).item.ID != fake.items[uploaded.(*Object).item.ID].ID {
		t.Fatalf("adopted UUID %q is not published", uploaded.(*Object).item.ID)
	}
	assertUploadTempEmpty(t, backend.uploadTempDir)
}

func TestNativeImportsWithSameBasenameRetainDistinctFormats(t *testing.T) {
	ctx := context.Background()
	client := &fakeClient{items: map[string]Item{}}
	backend, err := newFs(ctx, "test", "", client, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	imports := []struct {
		remote  string
		content []byte
	}{
		{remote: "File.pdf", content: validPDF()},
		{remote: "File.epub", content: validEPUB(t)},
	}
	for _, source := range imports {
		src := object.NewStaticObjectInfo(source.remote, time.Now(), int64(len(source.content)), true, nil, backend)
		if _, err := backend.Put(ctx, bytes.NewReader(source.content), src); err != nil {
			t.Fatalf("import %q: %v", source.remote, err)
		}
	}
	entries, err := backend.List(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	assertEntry(t, entries, "File.pdf.rmdoc", false)
	assertEntry(t, entries, "File.epub.rmdoc", false)
	if len(entries) != 2 {
		t.Fatalf("root entries = %#v, want exactly the two distinct imports", entries)
	}
}

func TestVFSDragAndDropCanonicalizesNativeDocumentAfterClose(t *testing.T) {
	tests := []struct {
		name      string
		fileName  string
		canonical string
		content   []byte
	}{
		{name: "PDF", fileName: "Dragged Report.pdf", canonical: "Dragged Report.pdf.rmdoc", content: validPDF()},
		{name: "EPUB", fileName: "Dragged Book.epub", canonical: "Dragged Book.epub.rmdoc", content: validEPUB(t)},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			client := &fakeClient{items: map[string]Item{
				"work": {ID: "work", Name: "Work", Kind: ItemDirectory},
			}}
			backend, err := newFs(ctx, "vfs-import-"+strings.ToLower(test.name), "", client, t.TempDir())
			if err != nil {
				t.Fatal(err)
			}

			oldCacheDir := config.GetCacheDir()
			if err := config.SetCacheDir(t.TempDir()); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := config.SetCacheDir(oldCacheDir); err != nil {
					t.Errorf("restore cache directory: %v", err)
				}
			})

			options := vfscommon.Opt
			options.CacheMode = vfscommon.CacheModeFull
			options.WriteBack = 0
			options.PollInterval = 0
			mounted := vfs.New(ctx, backend, &options)
			t.Cleanup(func() {
				mounted.WaitForWriters(5 * time.Second)
				if err := mounted.CleanUp(); err != nil {
					t.Errorf("clean up VFS: %v", err)
				}
				mounted.Shutdown()
			})

			remote := path.Join("Work", test.fileName)
			handle, err := mounted.OpenFile(remote, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
			if err != nil {
				t.Fatal(err)
			}
			split := len(test.content) / 2
			if _, err := handle.Write(test.content[:split]); err != nil {
				t.Fatal(err)
			}
			assertVFSNames(t, mounted, "Work", test.fileName)
			if len(client.uploads) != 0 {
				t.Fatalf("upload started before source close: %#v", client.uploads)
			}
			if _, err := handle.Write(test.content[split:]); err != nil {
				t.Fatal(err)
			}
			if err := handle.Close(); err != nil {
				t.Fatal(err)
			}

			assertVFSNames(t, mounted, "Work", test.canonical)
			if len(client.uploads) != 1 {
				t.Fatalf("upload calls = %#v", client.uploads)
			}
		})
	}
}

// A repeat copy is the common way a mount ends up showing both Report.pdf and
// Report.pdf.rmdoc: rclone cannot match the import-only source against its
// published representation, so it re-sends the document, and a refused
// writeback leaves VFS retrying it with the source name still visible.
func TestVFSRepeatedNativeImportStillCanonicalizesTheName(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	client := &fakeClient{items: map[string]Item{
		"work": {ID: "work", Name: "Work", Kind: ItemDirectory},
	}}
	backend, err := newFs(ctx, "vfs-repeat-import", "", client, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	oldCacheDir := config.GetCacheDir()
	if err := config.SetCacheDir(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := config.SetCacheDir(oldCacheDir); err != nil {
			t.Errorf("restore cache directory: %v", err)
		}
	})

	options := vfscommon.Opt
	options.CacheMode = vfscommon.CacheModeFull
	options.WriteBack = 0
	options.PollInterval = 0
	mounted := vfs.New(ctx, backend, &options)
	t.Cleanup(func() {
		mounted.WaitForWriters(5 * time.Second)
		if err := mounted.CleanUp(); err != nil {
			t.Errorf("clean up VFS: %v", err)
		}
		mounted.Shutdown()
	})

	content := validPDF()
	for attempt := 1; attempt <= 2; attempt++ {
		handle, err := mounted.OpenFile("Work/Report.pdf", os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
		if err != nil {
			t.Fatalf("attempt %d open: %v", attempt, err)
		}
		if _, err := handle.Write(content); err != nil {
			t.Fatalf("attempt %d write: %v", attempt, err)
		}
		if err := handle.Close(); err != nil {
			t.Fatalf("attempt %d close: %v", attempt, err)
		}
		assertVFSNames(t, mounted, "Work", "Report.pdf.rmdoc")
	}
	client.mu.Lock()
	defer client.mu.Unlock()
	if len(client.uploads) != 1 {
		t.Fatalf("upload calls = %#v, want only the first import", client.uploads)
	}
}

func TestNativeImportRenotifiesAfterVFSWriteback(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	client := &fakeClient{items: map[string]Item{}}
	backend, err := newFs(ctx, "test", "", client, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	notifications := make(chan string, 3)
	backend.ChangeNotify(ctx, func(remote string, entryType fs.EntryType) {
		if entryType == fs.EntryObject {
			notifications <- remote
		}
	}, make(chan time.Duration))

	content := validPDF()
	src := object.NewStaticObjectInfo("Report.pdf", time.Now(), int64(len(content)), true, nil, backend)
	if _, err := backend.Put(ctx, bytes.NewReader(content), src); err != nil {
		t.Fatal(err)
	}

	for index := 0; index < 3; index++ {
		select {
		case remote := <-notifications:
			if remote != "Report.pdf.rmdoc" {
				t.Fatalf("notification %d remote = %q", index, remote)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for notification %d", index)
		}
	}
}

func assertVFSNames(t *testing.T, mounted *vfs.VFS, dir string, want ...string) {
	t.Helper()
	entries, err := mounted.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	got := make([]string, len(entries))
	for index, entry := range entries {
		got[index] = entry.Name()
	}
	if strings.Join(got, "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("VFS entries in %q = %q, want %q", dir, got, want)
	}
}

func TestPutValidatesBeforeUpload(t *testing.T) {
	tests := []struct {
		name    string
		content []byte
	}{
		{name: "not a zip", content: []byte("not an rmdoc")},
		{name: "missing metadata", content: rmdocWithoutMetadata(t, uploadDocumentID)},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			client := &fakeClient{items: map[string]Item{}}
			cacheDir := t.TempDir()
			backend, err := newFs(ctx, "test", "", client, cacheDir)
			if err != nil {
				t.Fatal(err)
			}
			src := object.NewStaticObjectInfo("Invalid.rmdoc", time.Now(), int64(len(test.content)), true, nil, backend)
			uploaded, err := backend.Put(ctx, bytes.NewReader(test.content), src)
			if err == nil || uploaded != nil {
				t.Fatalf("Put = (%v, %v), want validation error", uploaded, err)
			}
			if len(client.uploads) != 0 {
				t.Fatalf("invalid archive reached client: %#v", client.uploads)
			}
			assertUploadTempEmpty(t, backend.uploadTempDir)
		})
	}
}

func TestPutCollisionAndOverwriteAreExplicit(t *testing.T) {
	ctx := context.Background()
	client := &fakeClient{
		items: map[string]Item{
			"existing": {ID: "existing", Name: "Existing", Kind: ItemDocument, Version: 1},
		},
		contents: map[string][]byte{"existing": rmdocArchive(t, "existing")},
	}
	backend, err := newFs(ctx, "test", "", client, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	content := validRMDOC(t, uploadDocumentID, 128)
	src := object.NewStaticObjectInfo("Existing.rmdoc", time.Now(), int64(len(content)), true, nil, backend)
	if uploaded, err := backend.Put(ctx, bytes.NewReader(content), src); !errors.Is(err, errDestinationExists) || uploaded != nil {
		t.Fatalf("collision Put = (%v, %v)", uploaded, err)
	}
	existing, err := backend.NewObject(ctx, "Existing.rmdoc")
	if err != nil {
		t.Fatal(err)
	}
	if err := existing.Update(ctx, bytes.NewReader(content), src); !errors.Is(err, fs.ErrorNotImplemented) {
		t.Fatalf("overwrite error = %v", err)
	}
	if len(client.uploads) != 0 {
		t.Fatalf("collision/overwrite invoked upload: %#v", client.uploads)
	}
}

func TestPutRejectsExistingUUIDAtDifferentPath(t *testing.T) {
	ctx := context.Background()
	client := &fakeClient{items: map[string]Item{
		uploadDocumentID: {ID: uploadDocumentID, Name: "Original", Kind: ItemDocument, Version: 1},
	}}
	backend, err := newFs(ctx, "test", "", client, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	content := validRMDOC(t, uploadDocumentID, 128)
	src := object.NewStaticObjectInfo("Different Name.rmdoc", time.Now(), int64(len(content)), true, nil, backend)
	if uploaded, err := backend.Put(ctx, bytes.NewReader(content), src); !errors.Is(err, errDestinationExists) || uploaded != nil {
		t.Fatalf("UUID collision Put = (%v, %v)", uploaded, err)
	}
	if len(client.uploads) != 0 {
		t.Fatalf("UUID collision invoked upload: %#v", client.uploads)
	}
}

func TestPutLargeFileUsesDiskStaging(t *testing.T) {
	ctx := context.Background()
	client := &fakeClient{items: map[string]Item{}}
	backend, err := newFs(ctx, "test", "", client, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	sourcePath := filepath.Join(t.TempDir(), "Large.rmdoc")
	writeRMDOC(t, sourcePath, uploadDocumentID, 32<<20)
	source, err := os.Open(sourcePath)
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	info, err := source.Stat()
	if err != nil {
		t.Fatal(err)
	}
	src := object.NewStaticObjectInfo("Large File.rmdoc", time.Now(), info.Size(), true, nil, backend)
	uploaded, err := backend.Put(ctx, source, src)
	if err != nil {
		t.Fatal(err)
	}
	if uploaded.Size() != -1 {
		t.Fatalf("transformed upload size = %d, want unknown", uploaded.Size())
	}
	assertUploadTempEmpty(t, backend.uploadTempDir)
}

func TestPutInterruptedWriteCleansUp(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	client := &fakeClient{items: map[string]Item{}}
	backend, err := newFs(context.Background(), "test", "", client, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	src := object.NewStaticObjectInfo("Interrupted.rmdoc", time.Now(), -1, true, nil, backend)
	if uploaded, err := backend.Put(ctx, bytes.NewReader(validRMDOC(t, uploadDocumentID, 128)), src); !errors.Is(err, context.Canceled) || uploaded != nil {
		t.Fatalf("interrupted Put = (%v, %v)", uploaded, err)
	}
	if len(client.uploads) != 0 {
		t.Fatalf("interrupted write invoked upload: %#v", client.uploads)
	}
	assertUploadTempEmpty(t, backend.uploadTempDir)
}

func TestPutRetryAfterRemoteError(t *testing.T) {
	ctx := context.Background()
	transient := errors.New("transient upload failure")
	client := &fakeClient{items: map[string]Item{}, uploadErrors: []error{transient, nil}}
	backend, err := newFs(ctx, "test", "", client, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	content := validRMDOC(t, uploadDocumentID, 128)
	src := object.NewStaticObjectInfo("Retry.rmdoc", time.Now(), int64(len(content)), true, nil, backend)
	if uploaded, err := backend.Put(ctx, bytes.NewReader(content), src); !errors.Is(err, transient) || uploaded != nil {
		t.Fatalf("first Put = (%v, %v)", uploaded, err)
	}
	if _, err := client.Get(ctx, uploadDocumentID); err == nil {
		t.Fatal("failed upload became visible")
	}
	uploaded, err := backend.Put(ctx, bytes.NewReader(content), src)
	if err != nil {
		t.Fatal(err)
	}
	if uploaded.(*Object).item.ID != uploadDocumentID || len(client.uploads) != 2 {
		t.Fatalf("retry result = %#v, calls = %#v", uploaded, client.uploads)
	}
	assertUploadTempEmpty(t, backend.uploadTempDir)
}

func validRMDOC(t *testing.T, id string, payloadSize int64) []byte {
	t.Helper()
	var buffer bytes.Buffer
	writeRMDOCTo(t, &buffer, id, payloadSize)
	return buffer.Bytes()
}

func validPDF() []byte {
	return []byte("%PDF-1.7\n1 0 obj\n<<>>\nendobj\ntrailer\n<<>>\n%%EOF\n")
}

func validEPUB(t *testing.T) []byte {
	t.Helper()
	return epubArchive(t, true)
}

func invalidEPUB(t *testing.T) []byte {
	t.Helper()
	return epubArchive(t, false)
}

func epubArchive(t *testing.T, includeContainer bool) []byte {
	t.Helper()
	var buffer bytes.Buffer
	writer := zip.NewWriter(&buffer)
	mimetypeHeader := &zip.FileHeader{Name: "mimetype", Method: zip.Store}
	mimetype, err := writer.CreateHeader(mimetypeHeader)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mimetype.Write([]byte("application/epub+zip")); err != nil {
		t.Fatal(err)
	}
	if includeContainer {
		container, err := writer.Create("META-INF/container.xml")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := container.Write([]byte(`<?xml version="1.0"?><container><rootfiles><rootfile full-path="OEBPS/content.opf" media-type="application/oebps-package+xml"/></rootfiles></container>`)); err != nil {
			t.Fatal(err)
		}
	}
	packageFile, err := writer.Create("OEBPS/content.opf")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := packageFile.Write([]byte(`<?xml version="1.0"?><package/>`)); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return buffer.Bytes()
}

func writeRMDOC(t *testing.T, filePath, id string, payloadSize int64) {
	t.Helper()
	file, err := os.Create(filePath)
	if err != nil {
		t.Fatal(err)
	}
	writeRMDOCTo(t, file, id, payloadSize)
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
}

func writeRMDOCTo(t *testing.T, dst io.Writer, id string, payloadSize int64) {
	t.Helper()
	writer := zip.NewWriter(dst)
	metadata, err := writer.Create(id + ".metadata")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := metadata.Write([]byte(`{"visibleName":"source","type":"DocumentType"}`)); err != nil {
		t.Fatal(err)
	}
	content, err := writer.Create(id + ".content")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := content.Write([]byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	payload, err := writer.CreateHeader(&zip.FileHeader{Name: id + ".payload", Method: zip.Store})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.CopyN(payload, zeroReader{}, payloadSize); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
}

func rmdocWithoutMetadata(t *testing.T, id string) []byte {
	t.Helper()
	var buffer bytes.Buffer
	writer := zip.NewWriter(&buffer)
	content, err := writer.Create(id + ".content")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = content.Write([]byte(`{}`))
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return buffer.Bytes()
}

type zeroReader struct{}

func (zeroReader) Read(buffer []byte) (int, error) {
	clear(buffer)
	return len(buffer), nil
}

func TestReadersEqual(t *testing.T) {
	block := bytes.Repeat([]byte("rmdoc payload "), 16<<10)
	tests := []struct {
		name        string
		left, right []byte
		want        bool
	}{
		{name: "empty", left: nil, right: nil, want: true},
		{name: "equal below one buffer", left: block[:1024], right: block[:1024], want: true},
		{name: "equal at the buffer boundary", left: block[:64<<10], right: block[:64<<10], want: true},
		{name: "equal across buffers", left: block, right: block, want: true},
		{name: "truncated at the buffer boundary", left: block[:64<<10], right: block[:(64<<10)-1], want: false},
		{name: "extra buffer", left: block[:64<<10], right: block[:(64<<10)+1], want: false},
		{name: "differs in a later buffer", left: block, right: append(append([]byte(nil), block[:len(block)-1]...), 'x'), want: false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := readersEqual(bytes.NewReader(test.left), bytes.NewReader(test.right))
			if err != nil {
				t.Fatal(err)
			}
			if got != test.want {
				t.Fatalf("readersEqual = %v, want %v", got, test.want)
			}
		})
	}
}

func assertUploadTempEmpty(t *testing.T, tempRoot string) {
	t.Helper()
	entries, err := os.ReadDir(tempRoot)
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("upload temp files remain: %v", entries)
	}
}

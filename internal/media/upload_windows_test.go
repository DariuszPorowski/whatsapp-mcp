package media

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
)

func TestReadUploadWithShortOutbox(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "Attachment outbox")
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	long, err := windows.UTF16PtrFromString(root)
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]uint16, len(root)+1)
	n, err := windows.GetShortPathName(long, &buf[0], uint32(len(buf)))
	if err != nil || n >= uint32(len(buf)) {
		t.Fatalf("get short outbox path: %d, %v", n, err)
	}
	short := windows.UTF16ToString(buf[:n])
	if filepath.Base(short) == filepath.Base(root) {
		t.Skip("8.3 names are disabled on this volume")
	}
	if err := os.WriteFile(filepath.Join(root, "note.txt"), []byte("approved"), 0600); err != nil {
		t.Fatal(err)
	}
	path, err := LocalFile(short, filepath.Join(short, "note.txt"), false)
	if err != nil {
		t.Fatal(err)
	}
	got, err := ReadUpload(short, path)
	if err != nil || string(got) != "approved" {
		t.Fatalf("read resolved attachment: %q, %v", got, err)
	}
	outside := filepath.Join(dir, "note.txt")
	if err := os.WriteFile(outside, []byte("private"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadUpload(short, outside); err == nil {
		t.Fatal("accepted a file outside the outbox")
	}
}

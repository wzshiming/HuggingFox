package hubserver

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"

	xetlocal "github.com/wzshiming/xet/storage/local"

	"github.com/wzshiming/xet/mirror/spool"
)

// Guards the spool naming spooledBytes relies on: a download keyed by its SHA-256 ETag spills to
// <origin>-<sha256>.spool and grows as bytes land.
func TestSpooledBytesTracksAnXetSpoolInFlight(t *testing.T) {
	dir := t.TempDir()
	st, err := xetlocal.NewStorage(xetlocal.WithBasePath(filepath.Join(dir, "store")))
	if err != nil {
		t.Fatal(err)
	}
	sp, err := spool.NewSpool(filepath.Join(dir, "spool"), st)
	if err != nil {
		t.Fatal(err)
	}
	data := make([]byte, 64<<20)
	sum := sha256.Sum256(data)
	oid := hex.EncodeToString(sum[:])
	it, err := sp.Accept(t.Context(), spool.Source{Origin: "https://huggingface.co", Key: "/m/resolve/main/w.bin", ETag: oid, Size: int64(len(data)), SHA256: oid})
	if err != nil {
		t.Fatal(err)
	}
	defer it.Release()
	half := len(data) / 2
	if _, err := it.Write(data[:half]); err != nil {
		t.Fatal(err)
	}
	if got := spooledBytes(filepath.Join(dir, "spool"), oid); got != int64(half) {
		names, _ := os.ReadDir(filepath.Join(dir, "spool"))
		t.Fatalf("spooled %d bytes, want %d; spool holds %v", got, half, names)
	}
	if got := spooledBytes(filepath.Join(dir, "spool"), "not-an-oid"); got != 0 {
		t.Errorf("malformed oid read %d", got)
	}
	if got := spooledBytes(filepath.Join(dir, "missing"), oid); got != 0 {
		t.Errorf("missing spool dir read %d", got)
	}
}

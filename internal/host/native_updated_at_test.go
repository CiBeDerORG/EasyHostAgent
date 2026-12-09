package host

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestNativeUpdatedAtReadsOnlyTrustedSuccessfulRecord(t *testing.T) {
	s := &Service{dataDir: t.TempDir()}
	path := filepath.Join(s.dataDir, "native-updated-at")
	if got := s.nativeUpdatedAt(); got != "" {
		t.Fatal("missing update record must be empty", got)
	}
	stamp := time.Now().UTC().Add(-time.Minute).Truncate(time.Second)
	if err := os.WriteFile(path, []byte(stamp.Format(time.RFC3339)+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	precise := stamp.Add(500 * time.Millisecond)
	if err := os.Chtimes(path, precise, precise); err != nil {
		t.Fatal(err)
	}
	if got := s.nativeUpdatedAt(); got != precise.Format(time.RFC3339Nano) {
		t.Fatalf("timestamp = %q, want %s", got, precise)
	}
	// 同一进程不必重启即可读取新记录。
	next := stamp.Add(time.Second)
	if err := os.WriteFile(path, []byte(next.Format(time.RFC3339)+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if got := s.nativeUpdatedAt(); got != next.Format(time.RFC3339Nano) {
		t.Fatalf("new marker not observed: %q", got)
	}
	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	if got := s.nativeUpdatedAt(); got != "" {
		t.Fatal("insecure record accepted", got)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(s.dataDir, "missing"), path); err != nil {
		t.Fatal(err)
	}
	if got := s.nativeUpdatedAt(); got != "" {
		t.Fatal("symlink accepted", got)
	}
}

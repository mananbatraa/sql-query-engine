package storage

import (
	"errors"
	"path/filepath"
	"runtime"
	"testing"
)

func TestOpenOSFileLocks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no flock")
	}
	path := filepath.Join(t.TempDir(), "x.db")
	f, err := OpenOSFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := OpenOSFile(path); !errors.Is(err, ErrLocked) {
		t.Fatalf("second open: got %v, want ErrLocked", err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	f, err = OpenOSFile(path)
	if err != nil {
		t.Fatalf("open after close: %v", err)
	}
	_ = f.Close()
}

package main

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nsgo-dev/nsgo/core"
)

func TestKeptFilesAreReadWhereTheUserKeepsThem(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "attachments")
	keep := keepFiles(dir)
	mine := filepath.Join(t.TempDir(), "notes.txt")
	if got, err := keep(core.File{Name: "notes.txt", Path: mine}); err != nil || got != mine {
		t.Fatalf("a file of the user's is kept as %q (%v), want it where it is", got, err)
	}

	// A screenshot, or a copy the platform made, is copied under a name of its own.
	data := []byte("\x89PNG pixels")
	opened := func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(data)), nil }
	var paths []string
	for _, f := range []core.File{{Name: "image.png", Opener: opened}, {Name: "image.png", Opener: opened}, {Name: "../*/x.png", Path: "/tmp/copy.png", Temporary: true}} {
		if f.Temporary {
			dup := filepath.Join(t.TempDir(), "copy.png")
			if err := os.WriteFile(dup, data, 0o600); err != nil {
				t.Fatal(err)
			}
			f.Path = dup
		}
		path, err := keep(f)
		if err != nil {
			t.Fatal(err)
		}
		if filepath.Dir(path) != dir || !strings.HasSuffix(path, ".png") {
			t.Fatalf("%q is kept as %q, outside %q or without its extension", f.Name, path, dir)
		}
		if kept, err := os.ReadFile(path); err != nil || !bytes.Equal(kept, data) {
			t.Fatalf("%q kept %q (%v)", f.Name, kept, err)
		}
		paths = append(paths, path)
	}
	if paths[0] == paths[1] {
		t.Fatalf("two screenshots share %q", paths[0])
	}
}

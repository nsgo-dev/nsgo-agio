package main

import (
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/nsgo-dev/nsgo/core"
)

// keepFiles makes what the user pastes or drops into a composer readable by the agents, which run on this computer: a file of the user's is read where it is, and anything else, such as a screenshot, is copied into dir under a name of its own, so a resumed conversation still finds it.
func keepFiles(dir string) func(core.File) (string, error) {
	return func(f core.File) (string, error) {
		if f.Path != "" && !f.Temporary {
			return f.Path, nil
		}
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return "", err
		}
		in, err := f.Open()
		if err != nil {
			return "", err
		}
		defer in.Close()
		out, err := os.CreateTemp(dir, "*-"+fileName(f.Name))
		if err != nil {
			return "", err
		}
		if _, err := io.Copy(out, in); err != nil {
			out.Close()
			os.Remove(out.Name())
			return "", err
		}
		if err := out.Close(); err != nil {
			os.Remove(out.Name())
			return "", err
		}
		return out.Name(), nil
	}
}

// fileName is name as a file's own, without directories or the asterisk os.CreateTemp replaces.
func fileName(name string) string {
	name = strings.ReplaceAll(filepath.Base(filepath.Clean("/"+name)), "*", "")
	if name == "" || name == "/" || name == "." {
		return "file"
	}
	return name
}

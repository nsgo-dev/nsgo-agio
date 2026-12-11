package chatview

import (
	"bytes"
	"io"
	"mime"
	"slices"
	"strings"

	"github.com/nsgo-dev/nsgo/core"
)

// attachment is a file a composer sends with its message: its name, its path on the backend's computer and, for an image, its picture.
type attachment struct {
	name, path string
	preview    core.ImageSource
}

// pastedFile is a file the clipboard held as one Model.Keep takes; one without a name, such as a screenshot, is called after its type, as image.png.
func pastedFile(p core.PastedFile) core.File {
	name := p.Name
	if name == "" {
		name = "image" + extension(p.MIME)
	}
	data := p.Data
	return core.File{Name: name, MIME: p.MIME, Size: int64(len(data)),
		Opener: func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(data)), nil }}
}

// extension is the usual file extension of a media type, which tells agents and the backend an image from other files.
func extension(mediaType string) string {
	switch mediaType {
	case "image/png":
		return ".png"
	case "image/jpeg":
		return ".jpg"
	case "image/gif":
		return ".gif"
	case "image/webp":
		return ".webp"
	}
	if exts, _ := mime.ExtensionsByType(mediaType); len(exts) > 0 {
		return exts[0]
	}
	return ""
}

// isImage says whether a media type is a picture the composer can show.
func isImage(mediaType string) bool { return strings.HasPrefix(mediaType, "image/") }

// newFiles holds a composer's attachments, told apart by their paths.
func newFiles(cx *core.Scope) *core.Signal[[]attachment] {
	return core.NewSignalFunc(cx, []attachment(nil), func(a, b []attachment) bool {
		return slices.EqualFunc(a, b, func(x, y attachment) bool { return x.path == y.path })
	})
}

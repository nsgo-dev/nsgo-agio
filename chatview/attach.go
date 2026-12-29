package chatview

import (
	"bytes"
	"io"
	"mime"
	"slices"
	"strings"
	"sync/atomic"

	"github.com/nsgo-dev/nsgo/core"
)

// attachment is a file a composer sends with its message: its name, its path on the backend's computer and, for an image, its picture. Its id is its own among all attachments, as the same file may come twice.
type attachment struct {
	id         uint64
	name, path string
	preview    core.ImageSource
}

// attachments counts the attachments made, for their ids.
var attachments atomic.Uint64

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

// newFiles holds a composer's attachments, each its own even when the same file comes twice, so removing one leaves the others.
func newFiles(cx *core.Scope) *core.Signal[[]*attachment] {
	return core.NewSignalFunc(cx, []*attachment(nil), slices.Equal[[]*attachment])
}

package builtin

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"image"
	"image/draw"
	"image/jpeg"
	"image/png"
	"io"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

const (
	agioImageScheme    = "agio-image:"
	imageBlobsDirName  = "image-blobs"
	maxImageReadBytes  = 20 << 20 // 20 MiB raw file read cap
	maxImageStoreBytes = 4 << 20  // 4 MiB stored/wire budget for PNG/JPEG
)

// detectImageMIME inspects magic bytes to identify supported image formats
// (PNG, JPEG, GIF, WebP) without trusting file extensions.
func detectImageMIME(data []byte) string {
	switch {
	case len(data) >= 8 && bytes.Equal(data[:8], []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}):
		return "image/png"
	case len(data) >= 3 && data[0] == 0xff && data[1] == 0xd8 && data[2] == 0xff:
		return "image/jpeg"
	case len(data) >= 6 && (bytes.Equal(data[:6], []byte("GIF87a")) || bytes.Equal(data[:6], []byte("GIF89a"))):
		return "image/gif"
	case len(data) >= 12 && bytes.Equal(data[:4], []byte("RIFF")) && bytes.Equal(data[8:12], []byte("WEBP")):
		return "image/webp"
	default:
		return ""
	}
}

func isValidImageSHA(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func isRemoteOrInlineImageRef(u string) bool {
	u = strings.TrimSpace(u)
	return u == "" ||
		strings.HasPrefix(u, "data:") ||
		strings.HasPrefix(u, "http://") ||
		strings.HasPrefix(u, "https://") ||
		strings.HasPrefix(u, agioImageScheme)
}

func parseLocalImageRef(raw string) (string, error) {
	ref := strings.TrimSpace(raw)
	if ref == "" {
		return "", errors.New("empty image path")
	}
	low := strings.ToLower(ref)
	if strings.HasPrefix(low, "file://") {
		u, err := url.Parse(ref)
		if err != nil {
			return "", fmt.Errorf("invalid file URI: %w", err)
		}
		if u.Host != "" && !strings.EqualFold(u.Host, "localhost") {
			return "", fmt.Errorf("remote file URI host %q is not allowed", u.Host)
		}
		p := u.Path
		if runtime.GOOS == "windows" && len(p) >= 3 && p[0] == '/' && p[2] == ':' {
			p = p[1:]
		}
		return filepath.FromSlash(p), nil
	}
	return ref, nil
}

func resolveAllowedRoots(workDir, sessionDir string) []string {
	candidates := []string{workDir, sessionDir, os.TempDir()}
	roots := make([]string, 0, len(candidates))
	seen := map[string]bool{}
	for _, dir := range candidates {
		dir = strings.TrimSpace(dir)
		if dir == "" {
			continue
		}
		abs, err := filepath.Abs(dir)
		if err != nil {
			continue
		}
		if real, err := filepath.EvalSymlinks(abs); err == nil {
			abs = real
		}
		abs = filepath.Clean(abs)
		if !seen[abs] {
			seen[abs] = true
			roots = append(roots, abs)
		}
	}
	return roots
}

func isPathWithin(target, root string) bool {
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func resolveAllowedImagePath(rawRef, workDir, sessionDir string) (string, error) {
	p, err := parseLocalImageRef(rawRef)
	if err != nil {
		return "", err
	}
	if !filepath.IsAbs(p) {
		if strings.TrimSpace(workDir) != "" {
			p = filepath.Join(workDir, p)
		} else if abs, aerr := filepath.Abs(p); aerr == nil {
			p = abs
		}
	}
	realPath, err := filepath.EvalSymlinks(p)
	if err != nil {
		return "", fmt.Errorf("cannot access image %q: %w", rawRef, err)
	}
	realPath = filepath.Clean(realPath)

	roots := resolveAllowedRoots(workDir, sessionDir)
	allowed := false
	for _, root := range roots {
		if isPathWithin(realPath, root) {
			allowed = true
			break
		}
	}
	if !allowed {
		return "", fmt.Errorf("image path %q is outside allowed directories", rawRef)
	}
	info, err := os.Stat(realPath)
	if err != nil {
		return "", fmt.Errorf("cannot stat image %q: %w", rawRef, err)
	}
	if info.IsDir() {
		return "", fmt.Errorf("image path %q is a directory", rawRef)
	}
	if info.Size() > maxImageReadBytes {
		return "", fmt.Errorf("image %q exceeds %d MiB limit (%d bytes)", rawRef, maxImageReadBytes>>20, info.Size())
	}
	return realPath, nil
}

func readAndPrepareImageFile(realPath, rawRef string) ([]byte, string, error) {
	f, err := os.Open(realPath)
	if err != nil {
		return nil, "", fmt.Errorf("cannot open image %q: %w", rawRef, err)
	}
	defer f.Close()

	data, err := io.ReadAll(io.LimitReader(f, maxImageReadBytes+1))
	if err != nil {
		return nil, "", fmt.Errorf("cannot read image %q: %w", rawRef, err)
	}
	if len(data) > maxImageReadBytes {
		return nil, "", fmt.Errorf("image %q exceeds %d MiB limit", rawRef, maxImageReadBytes>>20)
	}

	mime := detectImageMIME(data)
	if mime == "" {
		return nil, "", fmt.Errorf("file %q is not a supported image (expected PNG, JPEG, GIF, or WebP)", rawRef)
	}

	if len(data) > maxImageStoreBytes {
		resized, outMIME, rerr := downscaleImageToBudget(data, mime, maxImageStoreBytes)
		if rerr != nil {
			return nil, "", fmt.Errorf("image %q exceeds %d MiB limit: %w", rawRef, maxImageStoreBytes>>20, rerr)
		}
		data = resized
		mime = outMIME
	}
	return data, mime, nil
}

func downscaleImageToBudget(data []byte, mime string, maxBytes int) ([]byte, string, error) {
	if mime != "image/png" && mime != "image/jpeg" {
		return nil, "", fmt.Errorf("cannot resize %s beyond %d bytes", mime, maxBytes)
	}
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, "", fmt.Errorf("decode %s: %w", mime, err)
	}
	bounds := img.Bounds()
	srcW, srcH := bounds.Dx(), bounds.Dy()
	if srcW <= 0 || srcH <= 0 {
		return nil, "", errors.New("empty image dimensions")
	}

	scale := math.Sqrt(float64(maxBytes)/float64(len(data))) * 0.9
	if scale > 0.9 {
		scale = 0.9
	}
	if scale < 0.15 {
		scale = 0.15
	}

	nrgba := toNRGBA(img)
	pngEnc := png.Encoder{CompressionLevel: png.BestSpeed}

	for attempt := 0; attempt < 10; attempt++ {
		dstW := max(int(math.Round(float64(srcW)*scale)), 1)
		dstH := max(int(math.Round(float64(srcH)*scale)), 1)
		scaled := scaleNRGBABilinear(nrgba, dstW, dstH)

		var buf bytes.Buffer
		if mime == "image/jpeg" {
			quality := 85
			if attempt >= 2 {
				quality = 75
			}
			if attempt >= 5 {
				quality = 65
			}
			err = jpeg.Encode(&buf, scaled, &jpeg.Options{Quality: quality})
		} else {
			err = pngEnc.Encode(&buf, scaled)
		}
		if err != nil {
			return nil, "", fmt.Errorf("encode %s: %w", mime, err)
		}
		if buf.Len() <= maxBytes {
			return buf.Bytes(), mime, nil
		}
		if dstW <= 1 && dstH <= 1 {
			break
		}
		scale *= 0.72
	}
	return nil, "", fmt.Errorf("could not downscale %s under %d bytes", mime, maxBytes)
}

func toNRGBA(src image.Image) *image.NRGBA {
	if existing, ok := src.(*image.NRGBA); ok && existing.Rect.Min.X == 0 && existing.Rect.Min.Y == 0 {
		return existing
	}
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	dst := image.NewNRGBA(image.Rect(0, 0, w, h))
	switch s := src.(type) {
	case *image.NRGBA:
		for y := 0; y < h; y++ {
			srcOff := (y+b.Min.Y-s.Rect.Min.Y)*s.Stride + (b.Min.X-s.Rect.Min.X)*4
			dstOff := y * dst.Stride
			copy(dst.Pix[dstOff:dstOff+w*4], s.Pix[srcOff:srcOff+w*4])
		}
	case *image.YCbCr:
		// Use image/draw's fast YCbCr->RGBA conversion (opaque JPEG pixels
		// have identical premultiplied and non-premultiplied RGB bytes).
		rgba := &image.RGBA{Pix: dst.Pix, Stride: dst.Stride, Rect: dst.Rect}
		draw.Draw(rgba, dst.Rect, s, b.Min, draw.Src)
	case *image.RGBA:
		for y := 0; y < h; y++ {
			srcRow := (y+b.Min.Y-s.Rect.Min.Y)*s.Stride + (b.Min.X-s.Rect.Min.X)*4
			dstRow := y * dst.Stride
			for x := 0; x < w; x++ {
				si := srcRow + x*4
				di := dstRow + x*4
				a := s.Pix[si+3]
				if a == 0xff {
					dst.Pix[di+0] = s.Pix[si+0]
					dst.Pix[di+1] = s.Pix[si+1]
					dst.Pix[di+2] = s.Pix[si+2]
					dst.Pix[di+3] = 0xff
				} else if a == 0 {
					dst.Pix[di+0] = 0
					dst.Pix[di+1] = 0
					dst.Pix[di+2] = 0
					dst.Pix[di+3] = 0
				} else {
					dst.Pix[di+0] = uint8(min(int(s.Pix[si+0])*255/int(a), 255))
					dst.Pix[di+1] = uint8(min(int(s.Pix[si+1])*255/int(a), 255))
					dst.Pix[di+2] = uint8(min(int(s.Pix[si+2])*255/int(a), 255))
					dst.Pix[di+3] = a
				}
			}
		}
	default:
		draw.Draw(dst, dst.Rect, src, b.Min, draw.Src)
	}
	return dst
}

// scaleNRGBABilinear performs lightweight proportional bilinear downscaling
// using only Go's standard image package.
func scaleNRGBABilinear(src *image.NRGBA, dstW, dstH int) *image.NRGBA {
	srcW := src.Rect.Dx()
	srcH := src.Rect.Dy()
	dst := image.NewNRGBA(image.Rect(0, 0, dstW, dstH))
	if srcW == 0 || srcH == 0 || dstW == 0 || dstH == 0 {
		return dst
	}
	xRatio := float64(srcW) / float64(dstW)
	yRatio := float64(srcH) / float64(dstH)

	// Precompute X sampling coordinates and 8-bit fixed-point weights.
	x0s := make([]int, dstW)
	x1s := make([]int, dstW)
	fxs := make([]uint32, dstW)
	for dx := 0; dx < dstW; dx++ {
		sx := (float64(dx)+0.5)*xRatio - 0.5
		if sx < 0 {
			sx = 0
		}
		x0 := int(sx)
		x1 := x0 + 1
		if x0 >= srcW-1 {
			x0 = srcW - 1
			x1 = srcW - 1
		}
		x0s[dx] = x0 * 4
		x1s[dx] = x1 * 4
		fxs[dx] = uint32((sx - float64(x0)) * 256)
	}

	sPix := src.Pix
	dPix := dst.Pix
	for dy := 0; dy < dstH; dy++ {
		sy := (float64(dy)+0.5)*yRatio - 0.5
		if sy < 0 {
			sy = 0
		}
		y0 := int(sy)
		y1 := y0 + 1
		if y0 >= srcH-1 {
			y0 = srcH - 1
			y1 = srcH - 1
		}
		fy := uint32((sy - float64(y0)) * 256)
		ify := 256 - fy
		iy0 := y0 * src.Stride
		iy1 := y1 * src.Stride
		dstRow := dy * dst.Stride

		for dx := 0; dx < dstW; dx++ {
			fx := fxs[dx]
			ifx := 256 - fx
			w00 := ifx * ify
			w10 := fx * ify
			w01 := ifx * fy
			w11 := fx * fy

			p00 := iy0 + x0s[dx]
			p10 := iy0 + x1s[dx]
			p01 := iy1 + x0s[dx]
			p11 := iy1 + x1s[dx]
			di := dstRow + dx*4

			dPix[di+0] = uint8((uint32(sPix[p00+0])*w00 + uint32(sPix[p10+0])*w10 + uint32(sPix[p01+0])*w01 + uint32(sPix[p11+0])*w11 + 32768) >> 16)
			dPix[di+1] = uint8((uint32(sPix[p00+1])*w00 + uint32(sPix[p10+1])*w10 + uint32(sPix[p01+1])*w01 + uint32(sPix[p11+1])*w11 + 32768) >> 16)
			dPix[di+2] = uint8((uint32(sPix[p00+2])*w00 + uint32(sPix[p10+2])*w10 + uint32(sPix[p01+2])*w01 + uint32(sPix[p11+2])*w11 + 32768) >> 16)
			dPix[di+3] = uint8((uint32(sPix[p00+3])*w00 + uint32(sPix[p10+3])*w10 + uint32(sPix[p01+3])*w01 + uint32(sPix[p11+3])*w11 + 32768) >> 16)
		}
	}
	return dst
}

// freezeImageFile validates, optionally downscales, and stores a local image
// file in <sessionDir>/image-blobs/<sha256>, returning "agio-image:<sha256>".
func freezeImageFile(rawRef, workDir, sessionDir string) (string, error) {
	if strings.TrimSpace(sessionDir) == "" {
		return "", errors.New("session directory is required to freeze images")
	}
	realPath, err := resolveAllowedImagePath(rawRef, workDir, sessionDir)
	if err != nil {
		return "", err
	}
	data, _, err := readAndPrepareImageFile(realPath, rawRef)
	if err != nil {
		return "", err
	}
	sha := shaHex(data)
	blobDir := filepath.Join(sessionDir, imageBlobsDirName)
	if err := os.MkdirAll(blobDir, 0o755); err != nil {
		return "", fmt.Errorf("create image-blobs dir: %w", err)
	}
	blobPath := filepath.Join(blobDir, sha)
	if _, err := os.Stat(blobPath); err != nil {
		tmp, terr := os.CreateTemp(blobDir, ".blob-*")
		if terr != nil {
			return "", fmt.Errorf("create temp image blob: %w", terr)
		}
		tmpName := tmp.Name()
		if _, werr := tmp.Write(data); werr != nil {
			_ = tmp.Close()
			_ = os.Remove(tmpName)
			return "", fmt.Errorf("write image blob: %w", werr)
		}
		if cerr := tmp.Close(); cerr != nil {
			_ = os.Remove(tmpName)
			return "", fmt.Errorf("close image blob: %w", cerr)
		}
		if rerr := os.Rename(tmpName, blobPath); rerr != nil {
			_ = os.Remove(tmpName)
			// If another writer placed the same content-addressed blob, accept it.
			if _, serr := os.Stat(blobPath); serr != nil {
				return "", fmt.Errorf("store image blob: %w", rerr)
			}
		}
	}
	return agioImageScheme + sha, nil
}

// loadFrozenImage reads an agio-image:<sha256> blob from sessionDir and
// recovers its MIME type from magic bytes.
func loadFrozenImage(uri, sessionDir string) (mime string, b64 string, ok bool) {
	sha, found := strings.CutPrefix(strings.TrimSpace(uri), agioImageScheme)
	if !found || !isValidImageSHA(sha) || strings.TrimSpace(sessionDir) == "" {
		return "", "", false
	}
	blobPath := filepath.Join(sessionDir, imageBlobsDirName, sha)
	data, err := os.ReadFile(blobPath)
	if err != nil || len(data) == 0 {
		return "", "", false
	}
	mime = detectImageMIME(data)
	if mime == "" {
		return "", "", false
	}
	return mime, base64.StdEncoding.EncodeToString(data), true
}

// resolveImageURLForSession expands agio-image:<sha256> URIs from sessionDir's
// image-blobs directory, passes through data:/http(s):// URLs unchanged, and
// safely resolves any direct local file paths only within allowed directories.
func resolveImageURLForSession(u, workDir, sessionDir string) string {
	u = strings.TrimSpace(u)
	if u == "" || strings.HasPrefix(u, "data:") || strings.HasPrefix(u, "http://") || strings.HasPrefix(u, "https://") {
		return u
	}
	if strings.HasPrefix(u, agioImageScheme) {
		if mime, b64, ok := loadFrozenImage(u, sessionDir); ok {
			return "data:" + mime + ";base64," + b64
		}
		return ""
	}
	realPath, err := resolveAllowedImagePath(u, workDir, sessionDir)
	if err != nil {
		return ""
	}
	data, mime, err := readAndPrepareImageFile(realPath, u)
	if err != nil {
		return ""
	}
	return "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(data)
}

// freezeTranscriptImages freezes any local file image references inside items
// into <sessionDir>/image-blobs/<sha256>, rewriting them to agio-image:<sha256>.
// Rejected references (outside allowed directories, non-image magic bytes, or
// oversized) are replaced with plain-text placeholders and reported as warnings.
func freezeTranscriptImages(items []map[string]any, workDir, sessionDir string) (changed bool, warnings []string) {
	freezeParts := func(parts []any) bool {
		mod := false
		for i, pAny := range parts {
			m, ok := pAny.(map[string]any)
			if !ok {
				continue
			}
			kind, _ := m["type"].(string)
			if kind != "image_url" && kind != "input_image" && kind != "image" {
				continue
			}
			rawRef := rawImageURL(m)
			if isRemoteOrInlineImageRef(rawRef) {
				continue
			}
			uri, err := freezeImageFile(rawRef, workDir, sessionDir)
			if err != nil {
				textType := "text"
				if kind == "input_image" {
					textType = "input_text"
				}
				parts[i] = map[string]any{
					"type": textType,
					"text": fmt.Sprintf("[image skipped: %v]", err),
				}
				warnings = append(warnings, fmt.Sprintf("[harness] skipped local image %q: %v", rawRef, err))
				mod = true
				continue
			}
			switch kind {
			case "image_url":
				m["image_url"] = map[string]any{"url": uri}
				delete(m, "url")
				delete(m, "path")
				delete(m, "source")
			case "input_image":
				m["image_url"] = uri
				delete(m, "url")
				delete(m, "path")
				delete(m, "source")
			case "image":
				m["path"] = uri
				delete(m, "image_url")
				delete(m, "url")
				delete(m, "source")
			}
			mod = true
		}
		return mod
	}

	for _, it := range items {
		if parts, ok := it["content"].([]any); ok {
			if freezeParts(parts) {
				it["content"] = parts
				changed = true
			}
		}
		if it["type"] == "function_call_output" {
			if parts, ok := it["output"].([]any); ok {
				if freezeParts(parts) {
					it["output"] = parts
					changed = true
				}
			}
		}
	}
	return changed, warnings
}

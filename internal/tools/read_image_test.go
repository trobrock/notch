package tools

import (
	"bytes"
	"context"
	"encoding/base64"
	"image"
	"image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReadImagesByContent(t *testing.T) {
	for _, tc := range []struct {
		kind   string
		encode func(io.Writer, image.Image) error
	}{
		{"image/png", png.Encode},
		{"image/jpeg", func(w io.Writer, im image.Image) error { return jpeg.Encode(w, im, nil) }},
		{"image/gif", func(w io.Writer, im image.Image) error { return gif.Encode(w, im, nil) }},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			dir := t.TempDir()
			var original bytes.Buffer
			if err := tc.encode(&original, image.NewRGBA(image.Rect(0, 0, 4, 7))); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "picture.txt"), original.Bytes(), 0600); err != nil {
				t.Fatal(err)
			}
			result, err := NewRead(dir).Execute(context.Background(), []byte(`{"path":"picture.txt","offset":3,"limit":1}`), nil)
			if err != nil {
				t.Fatal(err)
			}
			if result.Image == nil || result.Image.MIMEType != tc.kind || result.Image.Data != base64.StdEncoding.EncodeToString(original.Bytes()) || !strings.Contains(result.Content, "4 × 7") {
				t.Fatalf("read image result: %+v", result)
			}
		})
	}
}

func TestReadRejectsOversizedAndInvalidImages(t *testing.T) {
	dir := t.TempDir()
	for _, tc := range []struct {
		name, want string
		data       []byte
	}{
		{"too large", "exceeds the 3 MiB limit", append([]byte("GIF89a"), make([]byte, maxReadImageBytes)...)},
		{"too wide", "8000 pixels", []byte("GIF89a\x41\x1f\x01\x00\x00\x00\x00")},
		{"bad header", "read image", []byte("GIF89a")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(filepath.Join(dir, "picture"), tc.data, 0600); err != nil {
				t.Fatal(err)
			}
			result, err := NewRead(dir).Execute(context.Background(), []byte(`{"path":"picture"}`), nil)
			if err == nil || !strings.Contains(err.Error(), tc.want) || result.Image != nil {
				t.Fatalf("got %+v, %v; want %q and no image", result, err, tc.want)
			}
		})
	}
}

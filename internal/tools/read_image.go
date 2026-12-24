package tools

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"net/http"

	"github.com/trobrock/notch/internal/extension"
	"github.com/trobrock/notch/internal/model"
)

const maxReadImageBytes = 3 * 1024 * 1024

func readImageType(reader *bufio.Reader) string {
	header, _ := reader.Peek(512)
	switch kind := http.DetectContentType(header); kind {
	case "image/png", "image/jpeg", "image/gif":
		return kind
	default:
		return ""
	}
}

func readImage(ctx context.Context, reader io.Reader, path, kind string) (extension.ToolResult, error) {
	if err := ctx.Err(); err != nil {
		return extension.ToolResult{}, err
	}
	data, err := io.ReadAll(io.LimitReader(reader, maxReadImageBytes+1))
	if err != nil {
		return extension.ToolResult{}, fmt.Errorf("read image %q: %w", path, err)
	}
	if len(data) > maxReadImageBytes {
		return extension.ToolResult{}, fmt.Errorf("image %q exceeds the 3 MiB limit; resize or compress it before reading", path)
	}
	if err := ctx.Err(); err != nil {
		return extension.ToolResult{}, err
	}
	config, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return extension.ToolResult{}, fmt.Errorf("read image %q: %w", path, err)
	}
	if config.Width < 1 || config.Height < 1 || config.Width > 8000 || config.Height > 8000 {
		return extension.ToolResult{}, fmt.Errorf("image %q must be between 1 and 8000 pixels on each side", path)
	}
	return extension.ToolResult{
		Content: fmt.Sprintf("Read image %q (%s, %d × %d pixels).", path, kind, config.Width, config.Height),
		Image:   &model.Image{MIMEType: kind, Data: base64.StdEncoding.EncodeToString(data)},
	}, nil
}

package tools

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/Cyvadra/hephaestus/internal/media"
	"github.com/Cyvadra/hephaestus/internal/toolkit"
)

type ViewImageTool struct {
	enabled bool
	access  FileAccessConfig
}

func NewViewImageTool(enabled bool, access FileAccessConfig) *ViewImageTool {
	return &ViewImageTool{enabled: enabled, access: access}
}
func (*ViewImageTool) Name() string      { return "view_image" }
func (t *ViewImageTool) Available() bool { return t.enabled }
func (*ViewImageTool) Description() string {
	return "Inspect a local JPEG, PNG, GIF (first frame on its logical canvas), or static WebP image. Animated WebP is unsupported; convert it to PNG, JPEG, or GIF first. Always fits within 1280x768 (landscape/square) or 768x1280 (portrait), without upscaling. Does not send a file to the user or modify the source."
}
func (*ViewImageTool) Parameters() map[string]any {
	return map[string]any{"type": "object", "properties": map[string]any{"path": map[string]any{"type": "string", "description": "Local image path, relative to the Project or absolute under an allowed root."}}, "required": []string{"path"}, "additionalProperties": false}
}
func (t *ViewImageTool) Execute(ctx context.Context, args map[string]any) *toolkit.ToolResult {
	if !t.enabled {
		return toolkit.ErrorResult("view_image: unavailable because the configured shell backend is not local")
	}
	path, ok := args["path"].(string)
	if !ok || strings.TrimSpace(path) == "" {
		return toolkit.ErrorResult("view_image: path must be a non-empty string")
	}
	resolved, err := projectPath(ctx, path, t.access)
	if err != nil {
		return toolkit.ErrorResult("view_image: " + err.Error())
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return toolkit.ErrorResult("view_image: " + err.Error())
	}
	if !info.Mode().IsRegular() {
		return toolkit.ErrorResult("view_image: path must identify a regular file")
	}
	if info.Size() > media.MaxImageSourceBytes {
		return toolkit.ErrorResult("view_image: source exceeds 20 MiB; use a smaller image")
	}
	file, err := os.Open(resolved)
	if err != nil {
		return toolkit.ErrorResult("view_image: " + err.Error())
	}
	defer file.Close()
	info, err = file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return toolkit.ErrorResult("view_image: path must identify a regular file")
	}
	img, w, h, err := media.PrepareToolImage(file)
	if err != nil {
		return toolkit.ErrorResult("view_image: " + err.Error())
	}
	return &toolkit.ToolResult{ForLLM: fmt.Sprintf("Viewed image: source %dx%d, output %dx%d; resized: %t.", w, h, img.Width, img.Height, w != img.Width || h != img.Height), Images: []media.ToolImage{img}}
}

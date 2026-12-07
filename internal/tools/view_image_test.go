package tools

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"strings"

	"github.com/Cyvadra/hephaestus/internal/media"
	"github.com/Cyvadra/hephaestus/internal/store"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"testing"

	"github.com/Cyvadra/hephaestus/internal/toolkit"
)

func TestViewImageRejectsAnimatedWebP(t *testing.T) {
	root := t.TempDir()
	data := append([]byte("RIFF\x00\x00\x00\x00WEBPVP8X\x0a\x00\x00\x00"), make([]byte, 10)...)
	binary.LittleEndian.PutUint32(data[4:], uint32(len(data)-8))
	data[20] = 2
	if err := os.WriteFile(filepath.Join(root, "animated.webp"), data, 0600); err != nil {
		t.Fatal(err)
	}
	tool := NewViewImageTool(true, FileAccessConfig{})
	result := tool.Execute(toolkit.WithWorkspace(context.Background(), root), map[string]any{"path": "animated.webp"})
	if !result.IsError || len(result.Images) != 0 || len(result.Deliveries) != 0 || !strings.Contains(result.ForLLM, "view_image: animated WebP is unsupported; convert") {
		t.Fatalf("unexpected result: %+v", result)
	}
	if !strings.Contains(tool.Description(), "static WebP") || !strings.Contains(tool.Description(), "Animated WebP is unsupported") {
		t.Fatal("description advertises unsupported animation")
	}
}

func TestViewImage(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "image.wrong")
	var b bytes.Buffer
	if err := png.Encode(&b, image.NewNRGBA(image.Rect(0, 0, 3, 4))); err != nil {
		t.Fatal(err)
	}
	source := append([]byte(nil), b.Bytes()...)
	if err := os.WriteFile(path, source, 0600); err != nil {
		t.Fatal(err)
	}
	ctx := toolkit.WithWorkspace(context.Background(), root)
	tool := NewViewImageTool(true, FileAccessConfig{SharedRoots: []string{}})
	result := tool.Execute(ctx, map[string]any{"path": "image.wrong"})
	if result.IsError || len(result.Images) != 1 || len(result.Deliveries) != 0 {
		t.Fatalf("unexpected result text: %s", result.ForLLM)
	}
	got, _ := os.ReadFile(path)
	if !bytes.Equal(got, source) {
		t.Fatal("source changed")
	}
	// Persisted inputs are independent of subsequent source mutation/deletion.
	payload, err := json.Marshal(result.Images)
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := store.MarshalMessageSnapshot([]store.ChatMessage{{Role: "tool", ToolCallID: "call", ToolImages: payload}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("changed"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	restored, err := store.UnmarshalMessageSnapshot(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	var images []media.ToolImage
	if err := json.Unmarshal(restored[0].ToolImages, &images); err != nil {
		t.Fatal(err)
	}
	if len(images) != 1 || !bytes.Equal(images[0].Data, result.Images[0].Data) {
		t.Fatal("replay image changed with source")
	}
	if err := images[0].Validate(); err != nil {
		t.Fatal(err)
	}
	for _, args := range []map[string]any{nil, {"path": 3}, {"path": ""}, {"path": "missing"}, {"path": "."}, {"path": "../outside"}} {
		if r := tool.Execute(ctx, args); !r.IsError {
			t.Fatalf("accepted args %v", args)
		}
	}
	other := filepath.Join(t.TempDir(), "outside.png")
	if err := os.WriteFile(other, source, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(other, filepath.Join(root, "escape")); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{other, "escape"} {
		if r := tool.Execute(ctx, map[string]any{"path": path}); !r.IsError {
			t.Fatal("accepted outside path")
		}
	}
	if r := NewViewImageTool(true, FileAccessConfig{SharedRoots: []string{filepath.Dir(other)}}).Execute(ctx, map[string]any{"path": other}); r.IsError {
		t.Fatal(r.ForLLM)
	}
	if r := NewViewImageTool(true, FileAccessConfig{AllowOutsideProject: true}).Execute(ctx, map[string]any{"path": other}); r.IsError {
		t.Fatal(r.ForLLM)
	}
	disabled := NewViewImageTool(false, FileAccessConfig{})
	if disabled.Available() || !disabled.Execute(ctx, map[string]any{"path": path}).IsError {
		t.Fatal("unavailable tool ran")
	}
	schema := tool.Parameters()
	props := schema["properties"].(map[string]any)
	if len(props) != 1 || props["full_size"] != nil || schema["additionalProperties"] != false {
		t.Fatal("schema allows bypass")
	}
}

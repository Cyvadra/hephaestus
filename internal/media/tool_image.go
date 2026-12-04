package media

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"image"
	_ "image/gif"
	"image/jpeg"
	"image/png"
	"io"

	"golang.org/x/image/draw"
	_ "golang.org/x/image/webp"
)

const MaxImageSourceBytes = 20 << 20
const MaxImagePixels = 25_000_000
const MaxToolImageBytes = 4 << 20

// ToolImage is an immutable, processed model input, never a user delivery.
type ToolImage struct {
	Data   []byte `json:"data"`
	MIME   string `json:"mime"`
	Width  int    `json:"width"`
	Height int    `json:"height"`
}

// PrepareToolImage decodes the first frame and fits it without upscaling.
func PrepareToolImage(r io.Reader) (ToolImage, int, int, error) {
	data, err := io.ReadAll(io.LimitReader(r, MaxImageSourceBytes+1))
	if err != nil {
		return ToolImage{}, 0, 0, err
	}
	if len(data) > MaxImageSourceBytes {
		return ToolImage{}, 0, 0, fmt.Errorf("source exceeds 20 MiB; use a smaller image")
	}
	if err := checkStaticWebP(data); err != nil {
		return ToolImage{}, 0, 0, err
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return ToolImage{}, 0, 0, fmt.Errorf("decode image header: %w", err)
	}
	switch format {
	case "jpeg", "png", "gif", "webp":
	default:
		return ToolImage{}, 0, 0, fmt.Errorf("unsupported image format %q", format)
	}
	if cfg.Width < 1 || cfg.Height < 1 || cfg.Width > MaxImagePixels/cfg.Height {
		return ToolImage{}, 0, 0, fmt.Errorf("image exceeds 25 million pixels; use a smaller image")
	}
	src, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return ToolImage{}, 0, 0, fmt.Errorf("decode image: %w", err)
	}
	if format == "gif" {
		// gif.Decode returns only the first frame, whose bounds may be an
		// offset subrectangle of the logical screen. Preserve that geometry.
		canvas := image.NewNRGBA(image.Rect(0, 0, cfg.Width, cfg.Height))
		draw.Draw(canvas, src.Bounds(), src, src.Bounds().Min, draw.Src)
		src = canvas
	}
	w, h := FitToolImage(cfg.Width, cfg.Height)
	var output image.Image = src
	if w != cfg.Width || h != cfg.Height {
		dst := image.NewNRGBA(image.Rect(0, 0, w, h))
		draw.CatmullRom.Scale(dst, dst.Bounds(), src, src.Bounds(), draw.Src, nil)
		output = dst
	}
	var buf bytes.Buffer
	mime := "image/jpeg"
	if opaque, ok := output.(interface{ Opaque() bool }); !ok || !opaque.Opaque() {
		mime = "image/png"
		err = png.Encode(&buf, output)
	} else {
		err = jpeg.Encode(&buf, output, &jpeg.Options{Quality: 85})
	}
	if err != nil {
		return ToolImage{}, 0, 0, fmt.Errorf("encode image: %w", err)
	}
	if buf.Len() > MaxToolImageBytes {
		return ToolImage{}, 0, 0, fmt.Errorf("processed image exceeds 4 MiB; use a simpler image")
	}
	return ToolImage{Data: buf.Bytes(), MIME: mime, Width: w, Height: h}, cfg.Width, cfg.Height, nil
}

// checkStaticWebP inspects only bounded RIFF chunks, before invoking the decoder.
func checkStaticWebP(data []byte) error {
	if len(data) < 12 || string(data[:4]) != "RIFF" || string(data[8:12]) != "WEBP" {
		return nil
	}
	end := uint64(binary.LittleEndian.Uint32(data[4:8])) + 8
	if end < 12 || end > uint64(len(data)) {
		return fmt.Errorf("invalid WebP: truncated RIFF container")
	}
	for pos := uint64(12); pos < end; {
		if end-pos < 8 {
			return fmt.Errorf("invalid WebP: truncated chunk header")
		}
		size := uint64(binary.LittleEndian.Uint32(data[pos+4 : pos+8]))
		start := pos + 8
		next := start + size + size%2
		if next > end {
			return fmt.Errorf("invalid WebP: truncated chunk")
		}
		if string(data[pos:pos+4]) == "VP8X" {
			if size != 10 {
				return fmt.Errorf("invalid WebP: invalid VP8X chunk size")
			}
			if data[start]&0x02 != 0 {
				return fmt.Errorf("animated WebP is unsupported; convert to PNG, JPEG, or GIF first")
			}
		}
		pos = next
	}
	return nil
}

func FitToolImage(w, h int) (int, int) {
	mw, mh := 1280, 768
	if h > w {
		mw, mh = 768, 1280
	}
	scale := min(1.0, min(float64(mw)/float64(w), float64(mh)/float64(h)))
	return max(1, int(float64(w)*scale)), max(1, int(float64(h)*scale))
}

// Validate rejects malformed persisted images before constructing a request.
// ValidateHeader checks size, format, MIME and dimensions from the image
// header only, without decoding pixels.
func (i ToolImage) ValidateHeader() error {
	if len(i.Data) == 0 || len(i.Data) > MaxToolImageBytes {
		return fmt.Errorf("invalid tool image byte length")
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(i.Data))
	if err != nil {
		return fmt.Errorf("invalid tool image: %w", err)
	}
	if (format != "png" || i.MIME != "image/png") && (format != "jpeg" || i.MIME != "image/jpeg") {
		return fmt.Errorf("invalid tool image MIME")
	}
	if cfg.Width != i.Width || cfg.Height != i.Height || i.Width < 1 || i.Height < 1 {
		return fmt.Errorf("invalid tool image dimensions")
	}
	w, h := FitToolImage(i.Width, i.Height)
	if w != i.Width || h != i.Height {
		return fmt.Errorf("tool image exceeds dimension limits")
	}
	return nil
}

// Validate checks the metadata and fully decodes the pixels. Use
// ValidateHeader on hot paths such as per-request replay.
func (i ToolImage) Validate() error {
	if err := i.ValidateHeader(); err != nil {
		return err
	}
	if _, _, err := image.Decode(bytes.NewReader(i.Data)); err != nil {
		return fmt.Errorf("invalid tool image: %w", err)
	}
	return nil
}

package media

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"strings"
	"testing"
)

func TestFitToolImage(t *testing.T) {
	for _, tc := range []struct{ w, h, ow, oh int }{{2000, 1000, 1280, 640}, {1000, 2000, 640, 1280}, {2000, 2000, 768, 768}, {100, 50, 100, 50}, {1, 25000000, 1, 1280}, {25000000, 1, 1280, 1}, {1280, 768, 1280, 768}} {
		w, h := FitToolImage(tc.w, tc.h)
		if w != tc.ow || h != tc.oh {
			t.Fatalf("fit %dx%d = %dx%d", tc.w, tc.h, w, h)
		}
	}
}
func TestPrepareFormats(t *testing.T) {
	for _, format := range []string{"png", "jpeg", "gif"} {
		t.Run(format, func(t *testing.T) {
			src := image.NewRGBA(image.Rect(0, 0, 1600, 1000))
			for y := 0; y < 1000; y++ {
				for x := 0; x < 1600; x++ {
					src.Set(x, y, color.RGBA{R: 255, A: 255})
				}
			}
			var b bytes.Buffer
			switch format {
			case "png":
				if err := png.Encode(&b, src); err != nil {
					t.Fatal(err)
				}
			case "jpeg":
				if err := jpeg.Encode(&b, src, nil); err != nil {
					t.Fatal(err)
				}
			case "gif":
				if err := gif.Encode(&b, src, nil); err != nil {
					t.Fatal(err)
				}
			}
			out, w, h, err := PrepareToolImage(&b)
			if err != nil {
				t.Fatal(err)
			}
			if w != 1600 || h != 1000 || out.Width != 1228 || out.Height != 768 || out.MIME != "image/jpeg" {
				t.Fatalf("unexpected metadata: %dx%d -> %dx%d %s", w, h, out.Width, out.Height, out.MIME)
			}
			if err := out.Validate(); err != nil {
				t.Fatal(err)
			}
		})
	}
}
func TestPrepareTransparencyAndFirstFrame(t *testing.T) {
	transparent := image.NewNRGBA(image.Rect(0, 0, 2, 3))
	var b bytes.Buffer
	if err := png.Encode(&b, transparent); err != nil {
		t.Fatal(err)
	}
	out, _, _, err := PrepareToolImage(&b)
	if err != nil || out.MIME != "image/png" || out.Width != 2 || out.Height != 3 {
		t.Fatalf("transparent output: %s %v", out.MIME, err)
	}
	palette := color.Palette{color.RGBA{R: 255, A: 255}, color.RGBA{B: 255, A: 255}}
	first := image.NewPaletted(image.Rect(0, 0, 2, 2), palette)
	second := image.NewPaletted(first.Rect, palette)
	for i := range second.Pix {
		second.Pix[i] = 1
	}
	b.Reset()
	if err := gif.EncodeAll(&b, &gif.GIF{Image: []*image.Paletted{first, second}, Delay: []int{1, 1}}); err != nil {
		t.Fatal(err)
	}
	out, _, _, err = PrepareToolImage(&b)
	if err != nil {
		t.Fatal(err)
	}
	decoded, _, _ := image.Decode(bytes.NewReader(out.Data))
	r, _, blue, _ := decoded.At(0, 0).RGBA()
	if r < 60000 || blue > 1000 {
		t.Fatal("did not use first frame")
	}
}
func TestPrepareLimitsAndMalformed(t *testing.T) {
	for _, data := range [][]byte{nil, []byte("not an image"), bytes.Repeat([]byte{0}, MaxImageSourceBytes+1)} {
		if _, _, _, err := PrepareToolImage(bytes.NewReader(data)); err == nil {
			t.Fatal("accepted invalid source")
		}
	}
	// A valid PNG header declaring a huge image must fail before full decode.
	var b bytes.Buffer
	if err := png.Encode(&b, image.NewGray(image.Rect(0, 0, 1, 1))); err != nil {
		t.Fatal(err)
	}
	data := b.Bytes()
	binary.BigEndian.PutUint32(data[16:20], 25000001)
	binary.BigEndian.PutUint32(data[29:33], crc32.ChecksumIEEE(data[12:29]))
	if _, _, _, err := PrepareToolImage(bytes.NewReader(data)); err == nil || !strings.Contains(err.Error(), "25 million") {
		t.Fatalf("pixel guard: %v", err)
	}
}
func TestPrepareWebP(t *testing.T) {
	// Small lossless fixture from golang.org/x/image's BSD-licensed testdata.
	data, err := base64.StdEncoding.DecodeString("UklGRrIBAABXRUJQVlA4TKUBAAAvSsAYAA8w//M///MfeJAkbXvaSG7m8Q3GfYSBJekwQztm/IcZlgwnmWImn2BK7aFmBtnVir6q//8VOkFE/xm4baTIu8c48ArEo6+B3zFKYln3pqClSCKX0begFTAXFOLXHSyF8cCNcZEG4OywuA4KVVfJCiArU7GAgJI8+lJP/OKMT/fBAjevg1cYB7YVkFuWga2lyPi5I0HFy5YTpWIHg0RZpkniRVW9odHAKOwosWuOGdxIyn2OvaCDvhg/we6TwadPBPbqBV58MsLmMJ8yZnOWk8SRz4N+QoyPL+MnamzMvcE1rHNEr91F9GKZPVUcS9w7PhhH36suB9qPeYb/oLk6cuTiJ0wOK3m5h1cKjW6EVZCYMK7dxcKCBdgP9HkKr9gkAO2P8GKZGWVdIAatQa+1IDpt6qyorVwdy01xdW8Jkfk6xjEXmVQQ+HQdFr6OKhIN34dXWq0+0qr6EJSCeeVLH9+gvGTLyqM65PQ44ihzlTXxQKjKbAvshXgir7Lil9w4L2bvMycmjQcqXaMCO6BlY28i+FOLzbfI1vEqxAhotocAAA==")
	if err != nil {
		t.Fatal(err)
	}
	out, w, h, err := PrepareToolImage(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	if out.Width != w || out.Height != h {
		t.Fatal("small WebP was resized")
	}
	if err := out.Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestPrepareGIFLogicalCanvas(t *testing.T) {
	for _, size := range []int{100, 2000} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			palette := color.Palette{color.Transparent, color.RGBA{R: 255, A: 255}, color.RGBA{B: 255, A: 255}}
			rect := image.Rect(size/4, size/4, size/2, size/2)
			first := image.NewPaletted(rect, palette)
			for i := range first.Pix {
				first.Pix[i] = 1
			}
			first.SetColorIndex(rect.Min.X, rect.Min.Y, 0)
			second := image.NewPaletted(image.Rect(0, 0, size, size), palette)
			for i := range second.Pix {
				second.Pix[i] = 2
			}
			var b bytes.Buffer
			if err := gif.EncodeAll(&b, &gif.GIF{Image: []*image.Paletted{first, second}, Delay: []int{1, 1}, Config: image.Config{ColorModel: palette, Width: size, Height: size}}); err != nil {
				t.Fatal(err)
			}
			out, w, h, err := PrepareToolImage(&b)
			if err != nil {
				t.Fatal(err)
			}
			ow, oh := FitToolImage(size, size)
			if w != size || h != size || out.Width != ow || out.Height != oh || out.MIME != "image/png" {
				t.Fatalf("unexpected metadata: %+v %dx%d", out, w, h)
			}
			if err := out.Validate(); err != nil {
				t.Fatal(err)
			}
			decoded, _, err := image.Decode(bytes.NewReader(out.Data))
			if err != nil {
				t.Fatal(err)
			}
			if decoded.Bounds() != image.Rect(0, 0, ow, oh) {
				t.Fatal("encoded dimensions disagree")
			}
			for _, p := range []image.Point{{0, 0}, {ow * 3 / 4, oh * 3 / 4}} {
				if _, _, _, a := decoded.At(p.X, p.Y).RGBA(); a != 0 {
					t.Fatal("canvas background is not transparent")
				}
			}
			r, _, blue, a := decoded.At(ow*3/8, oh*3/8).RGBA()
			if r < 60000 || blue != 0 || a != 65535 {
				t.Fatal("first frame lost its position or color")
			}
			if size == 100 {
				if _, _, _, a := decoded.At(rect.Min.X, rect.Min.Y).RGBA(); a != 0 {
					t.Fatal("frame transparency lost")
				}
			}
		})
	}
}

func TestPrepareAnimatedAndMalformedWebP(t *testing.T) {
	chunk := func(name string, payload []byte) []byte {
		b := append([]byte(name), make([]byte, 4)...)
		binary.LittleEndian.PutUint32(b[4:], uint32(len(payload)))
		b = append(b, payload...)
		if len(payload)%2 != 0 {
			b = append(b, 0)
		}
		return b
	}
	riff := func(chunks []byte) []byte {
		b := append([]byte("RIFF\x00\x00\x00\x00WEBP"), chunks...)
		binary.LittleEndian.PutUint32(b[4:], uint32(len(b)-8))
		return b
	}
	vp8x := make([]byte, 10)
	vp8x[0] = 2
	animated := riff(append(chunk("JUNK", []byte{1}), chunk("VP8X", vp8x)...))
	if _, _, _, err := PrepareToolImage(bytes.NewReader(animated)); err == nil || !strings.Contains(err.Error(), "animated WebP is unsupported; convert") {
		t.Fatalf("animation error: %v", err)
	}
	oversized := chunk("JUNK", nil)
	binary.LittleEndian.PutUint32(oversized[4:], ^uint32(0))
	for _, data := range [][]byte{animated[:len(animated)-1], riff([]byte("VP8X")), riff(oversized), riff(chunk("VP8X", nil)), riff(chunk("VP8X", []byte{2})), riff(chunk("JUNK", []byte{1})[:9])} {
		if _, _, _, err := PrepareToolImage(bytes.NewReader(data)); err == nil || !strings.Contains(err.Error(), "invalid WebP") {
			t.Fatalf("malformed WebP error: %v", err)
		}
	}
}

func TestValidateToolImage(t *testing.T) {
	var b bytes.Buffer
	if err := png.Encode(&b, image.NewNRGBA(image.Rect(0, 0, 1, 1))); err != nil {
		t.Fatal(err)
	}
	good := ToolImage{Data: b.Bytes(), MIME: "image/png", Width: 1, Height: 1}
	if err := good.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []ToolImage{{}, {Data: good.Data, MIME: "image/jpeg", Width: 1, Height: 1}, {Data: good.Data, MIME: good.MIME, Width: 2, Height: 1}, {Data: []byte("bad"), MIME: good.MIME, Width: 1, Height: 1}} {
		if err := bad.Validate(); err == nil {
			t.Fatal("accepted malformed payload")
		}
	}
}

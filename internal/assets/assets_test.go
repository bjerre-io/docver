package assets

import (
	"bytes"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"testing"
)

func pngBytes(t *testing.T, w, h int) []byte {
	var b bytes.Buffer
	if err := png.Encode(&b, image.NewRGBA(image.Rect(0, 0, w, h))); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// jpegWithExif is a real JPEG with an APP1 Exif segment holding a fake GPS tag.
func jpegWithExif(t *testing.T) []byte {
	img := image.NewRGBA(image.Rect(0, 0, 3, 2))
	img.Set(0, 0, color.White)
	var b bytes.Buffer
	if err := jpeg.Encode(&b, img, nil); err != nil {
		t.Fatal(err)
	}
	payload := append([]byte("Exif\x00\x00"), []byte("GPSLatitude 30.2672 N")...)
	seg := append([]byte{0xFF, 0xE1, byte((len(payload) + 2) >> 8), byte(len(payload) + 2)}, payload...)
	out := append([]byte{}, b.Bytes()[:2]...)
	out = append(out, seg...)
	return append(out, b.Bytes()[2:]...)
}

func TestCheck(t *testing.T) {
	img, err := Check(pngBytes(t, 7, 5), "image/png")
	if err != nil || img.Ext != "png" || img.Width != 7 || img.Height != 5 {
		t.Fatalf("png: %+v %v", img, err)
	}
	if _, err := Check(pngBytes(t, 1, 1), "image/jpeg"); err == nil {
		t.Fatal("a PNG declared as JPEG was accepted")
	}
	if _, err := Check([]byte("#!/bin/sh\necho hi\n"), ""); err != ErrType {
		t.Fatalf("script: %v", err)
	}
	if _, err := Check([]byte("<html><script>alert(1)</script></html>"), "image/svg+xml"); err != ErrType {
		t.Fatalf("html as svg: %v", err)
	}

	j := jpegWithExif(t)
	if !bytes.Contains(j, []byte("GPSLatitude")) {
		t.Fatal("test JPEG has no EXIF")
	}
	img, err = Check(j, "image/jpeg")
	if err != nil || img.Ext != "jpg" || img.Width != 3 || img.Height != 2 {
		t.Fatalf("jpeg: %+v %v", img, err)
	}
	if bytes.Contains(img.Data, []byte("GPSLatitude")) || bytes.Contains(img.Data, []byte("Exif")) {
		t.Fatal("EXIF is still in the JPEG")
	}
	if _, err := jpeg.Decode(bytes.NewReader(img.Data)); err != nil {
		t.Fatalf("stripped JPEG doesn't decode: %v", err)
	}

	svg := []byte(`<?xml version="1.0"?><svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 120 40"><rect width="10" height="10"/></svg>`)
	img, err = Check(svg, "image/svg+xml")
	if err != nil || img.Ext != "svg" || img.Width != 120 || img.Height != 40 {
		t.Fatalf("svg: %+v %v", img, err)
	}
	if _, err := Check(make([]byte, MaxBytes+1), ""); err == nil {
		t.Fatal("over 10 MB accepted")
	}
}

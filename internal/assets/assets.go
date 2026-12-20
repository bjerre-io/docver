// Package assets checks and normalises uploaded images: the type from the bytes (not
// the declared one), EXIF and other metadata segments stripped from JPEGs (photos
// carry GPS positions), and the pixel size.
package assets

import (
	"bytes"
	"encoding/binary"
	"encoding/xml"
	"errors"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"strconv"
	"strings"

	_ "golang.org/x/image/webp"
)

// MaxBytes is the largest image accepted.
const MaxBytes = 10 << 20

// Image is a checked upload, ready to store.
type Image struct {
	Data   []byte
	Ext    string // png, jpg, webp, gif or svg
	Mime   string
	Width  int // 0 when unknown (an SVG without a size)
	Height int
}

var ErrType = errors.New("not a PNG, JPEG, WebP, GIF or SVG image")

var mimes = map[string]string{"png": "image/png", "jpg": "image/jpeg", "webp": "image/webp", "gif": "image/gif", "svg": "image/svg+xml"}

// Mime is the Content-Type for an extension.
func Mime(ext string) string { return mimes[ext] }

// Sniff names the type from the leading bytes.
func Sniff(b []byte) string {
	switch {
	case bytes.HasPrefix(b, []byte("\x89PNG\r\n\x1a\n")):
		return "png"
	case bytes.HasPrefix(b, []byte{0xFF, 0xD8, 0xFF}):
		return "jpg"
	case len(b) >= 12 && string(b[0:4]) == "RIFF" && string(b[8:12]) == "WEBP":
		return "webp"
	case bytes.HasPrefix(b, []byte("GIF87a")), bytes.HasPrefix(b, []byte("GIF89a")):
		return "gif"
	}
	head := strings.ToLower(strings.TrimSpace(string(b[:min(len(b), 1024)])))
	head = strings.TrimPrefix(head, "\ufeff")
	if (strings.HasPrefix(head, "<?xml") || strings.HasPrefix(head, "<svg") || strings.HasPrefix(head, "<!--")) && strings.Contains(string(bytes.ToLower(b)), "<svg") {
		return "svg"
	}
	return ""
}

// Check sniffs, normalises and measures an upload. declared is the request's
// Content-Type ("" to accept whatever the bytes are); a mismatch is refused.
func Check(b []byte, declared string) (*Image, error) {
	if len(b) == 0 {
		return nil, errors.New("empty upload")
	}
	if len(b) > MaxBytes {
		return nil, errors.New("an image may be up to 10 MB")
	}
	ext := Sniff(b)
	if ext == "" {
		return nil, ErrType
	}
	declared = strings.TrimSpace(strings.SplitN(declared, ";", 2)[0])
	if declared != "" && declared != "application/octet-stream" && declared != mimes[ext] && !(ext == "jpg" && declared == "image/jpg") {
		return nil, errors.New("the bytes are " + mimes[ext] + ", not " + declared)
	}
	img := &Image{Data: b, Ext: ext, Mime: mimes[ext]}
	if ext == "jpg" {
		s, err := StripJPEG(b)
		if err != nil {
			return nil, err
		}
		img.Data = s
	}
	if ext == "svg" {
		img.Width, img.Height = svgSize(b)
		return img, nil
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(img.Data))
	if err != nil {
		return nil, errors.New("the image can't be read: " + err.Error())
	}
	img.Width, img.Height = cfg.Width, cfg.Height
	return img, nil
}

// StripJPEG drops the APP1 (EXIF, XMP), APP13 (IPTC) and COM segments before the image
// data. APP0 (JFIF) and APP2 (ICC colour profile) stay. The EXIF orientation goes too,
// so a phone photo may show rotated; rotate it before uploading.
func StripJPEG(b []byte) ([]byte, error) {
	if len(b) < 4 || b[0] != 0xFF || b[1] != 0xD8 {
		return nil, errors.New("not a JPEG")
	}
	out := bytes.NewBuffer(make([]byte, 0, len(b)))
	out.Write(b[:2])
	i := 2
	for i+4 <= len(b) {
		if b[i] != 0xFF {
			return nil, errors.New("malformed JPEG")
		}
		marker := b[i+1]
		if marker == 0xFF { // fill byte
			i++
			continue
		}
		if marker == 0xDA || marker == 0xD9 { // start of scan or end: the rest is image data
			out.Write(b[i:])
			return out.Bytes(), nil
		}
		if marker >= 0xD0 && marker <= 0xD7 || marker == 0x01 { // no length
			out.Write(b[i : i+2])
			i += 2
			continue
		}
		n := int(binary.BigEndian.Uint16(b[i+2 : i+4]))
		if n < 2 || i+2+n > len(b) {
			return nil, errors.New("malformed JPEG segment")
		}
		drop := marker == 0xE1 || marker == 0xED || marker == 0xFE
		if !drop {
			out.Write(b[i : i+2+n])
		}
		i += 2 + n
	}
	return nil, errors.New("JPEG without image data")
}

// svgSize reads width and height (or the viewBox) from the root element, if numeric.
func svgSize(b []byte) (int, int) {
	d := xml.NewDecoder(bytes.NewReader(b))
	d.Strict = false
	for {
		t, err := d.Token()
		if err == io.EOF || err != nil {
			return 0, 0
		}
		se, ok := t.(xml.StartElement)
		if !ok || se.Name.Local != "svg" {
			continue
		}
		var w, h, vb string
		for _, a := range se.Attr {
			switch a.Name.Local {
			case "width":
				w = a.Value
			case "height":
				h = a.Value
			case "viewBox":
				vb = a.Value
			}
		}
		num := func(s string) int {
			s = strings.TrimSuffix(strings.TrimSpace(s), "px")
			f, err := strconv.ParseFloat(s, 64)
			if err != nil || f <= 0 {
				return 0
			}
			return int(f + 0.5)
		}
		if wi, hi := num(w), num(h); wi > 0 && hi > 0 {
			return wi, hi
		}
		if f := strings.Fields(strings.ReplaceAll(vb, ",", " ")); len(f) == 4 {
			return num(f[2]), num(f[3])
		}
		return 0, 0
	}
}

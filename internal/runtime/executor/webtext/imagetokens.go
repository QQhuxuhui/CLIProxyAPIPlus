package webtext

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"image"
	"math"
	"strings"

	"github.com/tidwall/gjson"
)

const (
	// imagePatchSize is the side of one image patch in pixels.
	imagePatchSize = 32
	// imageLowDetailSide bounds the longer side of a detail=low image.
	imageLowDetailSide = 512
	// imageHighDetailSide bounds the longer side of a detail=high image.
	imageHighDetailSide = 2048
	// imageHighDetailPatches bounds the patches of a detail=high image.
	imageHighDetailPatches = 2500
	// imageMaxSide is the largest side an image may have to be counted;
	// a larger image counts 0 tokens.
	imageMaxSide = 16384
	// imageScaleEpsilon absorbs floating point error when a scaled side is
	// an exact number of patches.
	imageScaleEpsilon = 1e-6
)

// imageTokens returns the input tokens the Codex line reports for one image
// of the given pixel size and detail (measured 2026-12-14 on 21 sizes and
// four detail values): floor(patches*1.2)+1, where a patch is 32x32 pixels.
// The default, "auto" and "original" count the image as sent; "low" first
// fits the longer side into 512; "high" fits the longer side into 2048 and
// then the patches into 2500. A size outside 1..16384 counts 0.
func imageTokens(width, height int, detail string) int64 {
	if width <= 0 || height <= 0 || width > imageMaxSide || height > imageMaxSide {
		return 0
	}
	w, h := float64(width), float64(height)
	var patches int64
	switch strings.ToLower(strings.TrimSpace(detail)) {
	case "low":
		if longer := math.Max(w, h); longer > imageLowDetailSide {
			scale := imageLowDetailSide / longer
			w, h = w*scale, h*scale
		}
		patches = ceilPatches(w) * ceilPatches(h)
	case "high":
		if longer := math.Max(w, h); longer > imageHighDetailSide {
			scale := imageHighDetailSide / longer
			w, h = w*scale, h*scale
		}
		patches = ceilPatches(w) * ceilPatches(h)
		if patches > imageHighDetailPatches {
			r := math.Sqrt(imagePatchSize * imagePatchSize * imageHighDetailPatches / (w * h))
			pw, ph := w*r/imagePatchSize, h*r/imagePatchSize
			// A side that is a whole number of patches up to floating
			// point error keeps that number.
			r *= math.Min(math.Floor(pw+imageScaleEpsilon)/pw, math.Floor(ph+imageScaleEpsilon)/ph)
			// One side is now a whole number of patches; the other is
			// rounded up (2048x1536 measures 57x43).
			patches = ceilPatches(w*r) * ceilPatches(h*r)
		}
	default:
		patches = ceilPatches(w) * ceilPatches(h)
	}
	if patches <= 0 {
		return 0
	}
	return patches*6/5 + 1
}

// ceilPatches returns the patches covering side pixels (a scaled side that
// is an exact number of patches up to floating point error is not rounded
// up).
func ceilPatches(side float64) int64 {
	return int64(math.Ceil(side/imagePatchSize - imageScaleEpsilon))
}

// imageMeter counts the image tokens of a request (codex-shape): every
// input_image block counts, a repeated image is decoded once.
type imageMeter struct {
	tokens int64
	sizes  map[[sha256.Size]byte][2]int
}

// add counts one input_image block. An image whose size cannot be read (not
// a base64 data URL, undecodable, unsupported format) counts 0: such a
// request is rejected by Build and produces no usage.
func (m *imageMeter) add(block gjson.Result) {
	url := block.Get("image_url")
	if url.IsObject() {
		url = url.Get("url")
	}
	raw := url.String()
	key := sha256.Sum256([]byte(raw))
	size, ok := m.sizes[key]
	if !ok {
		size = dataURLImageSize(raw)
		if m.sizes == nil {
			m.sizes = map[[sha256.Size]byte][2]int{}
		}
		m.sizes[key] = size
	}
	m.tokens += imageTokens(size[0], size[1], block.Get("detail").String())
}

// dataURLImageSize returns the pixel size of a base64 data URL image, or
// zeros when it cannot be read.
func dataURLImageSize(raw string) [2]int {
	meta, payload, ok := strings.Cut(raw, ",")
	if !ok || !strings.HasPrefix(meta, "data:image/") || !strings.HasSuffix(meta, ";base64") {
		return [2]int{}
	}
	if len(payload)/4*3 > maxImageBytes+3 {
		return [2]int{}
	}
	data, errDecode := base64.StdEncoding.DecodeString(payload)
	if errDecode != nil {
		if data, errDecode = base64.RawStdEncoding.DecodeString(strings.TrimRight(payload, "=")); errDecode != nil {
			return [2]int{}
		}
	}
	cfg, _, errConfig := image.DecodeConfig(bytes.NewReader(data))
	if errConfig != nil || cfg.Width <= 0 || cfg.Height <= 0 {
		return [2]int{}
	}
	return [2]int{cfg.Width, cfg.Height}
}

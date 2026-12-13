package webtext

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/runtime/executor/webimage"
	"github.com/tidwall/gjson"
	_ "golang.org/x/image/webp"
)

const (
	// maxImageBytes bounds one decoded input image.
	maxImageBytes = 20 << 20
	// uploadBlockDuration is how long an account that hit the upstream
	// upload protection limit is skipped for image requests (the upstream
	// window is one day; a restart only costs one cheap failed upload).
	uploadBlockDuration = 24 * time.Hour
)

// imageCollector gathers the distinct input images of one request in order.
// A nil collector rejects every image (images are off). In counting mode it
// enforces the limit and the data URL form without decoding; in lenient mode
// it only writes placeholders (public token count).
type imageCollector struct {
	max     int
	decode  bool
	lenient bool
	seen    map[[sha256.Size]byte]int
	images  []webimage.InputImage
}

func newImageCollector(max int, decode bool) *imageCollector {
	if max <= 0 {
		return nil
	}
	return &imageCollector{max: max, decode: decode}
}

// add records the image of an input_image block and returns the text
// placeholder that stands for it in the message.
func (c *imageCollector) add(block gjson.Result) (string, error) {
	if c == nil {
		return "", NewUnsupportedInput("input_image content")
	}
	url := block.Get("image_url")
	if url.IsObject() {
		url = url.Get("url")
	}
	raw := url.String()
	if c.seen == nil {
		c.seen = map[[sha256.Size]byte]int{}
	}
	key := sha256.Sum256([]byte(raw))
	if n, ok := c.seen[key]; ok {
		return imagePlaceholder(n), nil
	}
	if c.lenient {
		c.seen[key] = len(c.seen) + 1
		return imagePlaceholder(len(c.seen)), nil
	}
	if len(c.seen) >= c.max {
		return "", NewUnsupportedInput(fmt.Sprintf("more than %d images in one request", c.max))
	}
	meta, payload, ok := strings.Cut(raw, ",")
	if !ok || !strings.HasPrefix(meta, "data:image/") || !strings.HasSuffix(meta, ";base64") {
		return "", NewUnsupportedInput("only base64 data URL images are supported")
	}
	if c.decode {
		data, errDecode := base64.StdEncoding.DecodeString(payload)
		if errDecode != nil {
			if data, errDecode = base64.RawStdEncoding.DecodeString(strings.TrimRight(payload, "=")); errDecode != nil {
				return "", NewUnsupportedInput("image data is not valid base64")
			}
		}
		if len(data) == 0 || len(data) > maxImageBytes {
			return "", NewUnsupportedInput("image is empty or too large")
		}
		cfg, format, errConfig := image.DecodeConfig(bytes.NewReader(data))
		if errConfig != nil || cfg.Width <= 0 || cfg.Height <= 0 {
			return "", NewUnsupportedInput("image format is not supported")
		}
		c.images = append(c.images, webimage.InputImage{
			Filename: fmt.Sprintf("image-%d.%s", len(c.seen)+1, format),
			MIMEType: http.DetectContentType(data),
			Data:     data,
			Width:    cfg.Width,
			Height:   cfg.Height,
		})
	}
	c.seen[key] = len(c.seen) + 1
	return imagePlaceholder(len(c.seen)), nil
}

func imagePlaceholder(n int) string { return fmt.Sprintf("[Image #%d]", n) }

// uploadBlocks remembers the accounts that hit the upstream upload limit.
var uploadBlocks sync.Map // account key -> time.Time (blocked until)

func uploadBlocked(accountKey string, now time.Time) bool {
	until, ok := uploadBlocks.Load(accountKey)
	if !ok {
		return false
	}
	if now.Before(until.(time.Time)) {
		return true
	}
	uploadBlocks.Delete(accountKey)
	return false
}

func blockUploads(accountKey string, now time.Time) {
	uploadBlocks.Store(accountKey, now.Add(uploadBlockDuration))
}

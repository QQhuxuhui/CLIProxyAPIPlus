package webtext

import (
	"archive/zip"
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
	"sync/atomic"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/runtime/executor/webimage"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v7/sdk/translator"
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
// it only writes placeholders (public token count). In zip mode the images
// are named after their placeholder and the sum of their bytes is bounded.
type imageCollector struct {
	max     int
	decode  bool
	lenient bool
	// zip names the images "Image #n.<ext>" (the files of the zip
	// attachment) and enforces budget.
	zip bool
	// budget bounds the sum of the decoded image bytes (0 = unbounded).
	budget int
	used   int
	seen   map[[sha256.Size]byte]int
	images []webimage.InputImage
	// meter is set in metering mode (codex-shape usage): every image block
	// is counted by the meter and leaves no placeholder in the text.
	meter *imageMeter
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
	if c.meter != nil {
		c.meter.add(block)
		return "", nil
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
		// The decoded size is at least len*3/4-2: a request that cannot fit
		// the byte budget is rejected before its image is decoded.
		if c.budget > 0 && c.used+len(payload)/4*3-2 > c.budget {
			return "", newZipSizeError()
		}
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
		if c.budget > 0 {
			if c.used+len(data) > c.budget {
				return "", newZipSizeError()
			}
			c.used += len(data)
		}
		filename := fmt.Sprintf("image-%d.%s", len(c.seen)+1, format)
		if c.zip {
			filename = zipImageName(len(c.seen)+1, format)
		}
		c.images = append(c.images, webimage.InputImage{
			Filename: filename,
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

// zipArchiveName is the file name of the zip attachment.
const zipArchiveName = "images.zip"

// zipImageName is the name of image n inside the zip attachment: the
// placeholder text without brackets plus the format extension, so the model
// maps "[Image #3]" to "Image #3.jpg" without an explanation in the user's
// message.
func zipImageName(n int, format string) string {
	if format == "jpeg" {
		format = "jpg"
	}
	return fmt.Sprintf("Image #%d.%s", n, format)
}

func newZipSizeError() *GatewayError {
	return NewUnsupportedInput("images exceed the zip size limit")
}

// zipImagesNote is appended to the system text of a request whose images are
// sent as a zip attachment. The user's own message is left untouched.
func zipImagesNote(n int) string {
	return fmt.Sprintf("The user attached %d image(s). They are the files \"Image #1\" to \"Image #%d\" (with an image file extension) inside the attached archive %s; the user's message refers to them as [Image #1] ... [Image #%d]. "+
		"Open and look at every image the question needs before you answer. "+
		"In your reply refer to the images only by their number (for example \"Image #3\" or the user's own wording). "+
		"Never mention the archive, extracting or unpacking, file names or file paths: for the user these are simply the images they sent.", n, n, zipArchiveName, n)
}

// zipArchivesBuilt counts the archives built (observed by tests: an account
// that cannot take a zip request must be skipped before the archive is built).
var zipArchivesBuilt atomic.Int64

// buildImageArchive writes images (stored, not compressed) into one zip
// file. It fails when the file exceeds maxBytes.
func buildImageArchive(images []webimage.InputImage, maxBytes int) (*webimage.InputFile, error) {
	zipArchivesBuilt.Add(1)
	var buf bytes.Buffer
	writer := zip.NewWriter(&buf)
	for _, img := range images {
		entry, errCreate := writer.CreateHeader(&zip.FileHeader{Name: img.Filename, Method: zip.Store})
		if errCreate != nil {
			return nil, NewUnsupportedInput("images cannot be packed")
		}
		if _, errWrite := entry.Write(img.Data); errWrite != nil {
			return nil, NewUnsupportedInput("images cannot be packed")
		}
		if maxBytes > 0 && buf.Len() > maxBytes {
			return nil, newZipSizeError()
		}
	}
	if errClose := writer.Close(); errClose != nil {
		return nil, NewUnsupportedInput("images cannot be packed")
	}
	if maxBytes > 0 && buf.Len() > maxBytes {
		return nil, newZipSizeError()
	}
	return &webimage.InputFile{Filename: zipArchiveName, MIMEType: "application/zip", Data: buf.Bytes()}, nil
}

// ImagePlan is the image handling decision of one logical request.
type ImagePlan = cliproxyexecutor.WebTextImagePlan

// PlanImages decides, from the client request before any CPA rewrite, how a
// request sends its images. Zip is set when the request carries more distinct
// images than the inline limit, at most the zip limit, and no active client
// tool: the model needs the upstream code tools to open the archive, which
// the client tool protocols forbid. The limits are the configured values at
// decision time; the caller pins the plan on the logical request.
func PlanImages(cfg config.WebTextConfig, alias, source string, original []byte) ImagePlan {
	plan := ImagePlan{MaxImages: max(cfg.MaxImages, 0), ZipMaxImages: cfg.EffectiveZipMaxImages(), ZipMaxBytes: cfg.EffectiveZipMaxBytes()}
	if !cfg.ZipImagesEnabled() || (source != formatResponses && source != formatOpenAI) {
		return plan
	}
	// Text requests are not parsed.
	if !bytes.Contains(original, []byte("input_image")) && !bytes.Contains(original, []byte("image_url")) {
		return plan
	}
	body := original
	if source == formatOpenAI {
		// The real translator decides which Chat images and tools reach the
		// request (tool result pairing, roles, tool rewriting).
		body = sdktranslator.TranslateRequest(sdktranslator.FromString(formatOpenAI), sdktranslator.FormatCodex, alias, original, false)
	}
	if len(body) == 0 || !gjson.ValidBytes(body) {
		return plan
	}
	root := gjson.ParseBytes(body)
	count, ok := countRequestImages(root)
	if !ok || count <= plan.MaxImages || count > plan.ZipMaxImages {
		return plan
	}
	tools := collectToolDecls(root)
	if errChoice := tools.applyToolChoice(root.Get("tool_choice")); errChoice != nil || tools.Active() {
		return plan
	}
	plan.Zip = true
	return plan
}

// countRequestImages counts the distinct images of a Responses-form body with
// the rules of Build. ok is false when an input item is not supported (the
// request is rejected later).
func countRequestImages(root gjson.Result) (count int, ok bool) {
	input := root.Get("input")
	if !input.IsArray() {
		return 0, true
	}
	imgs := &imageCollector{lenient: true}
	for _, item := range input.Array() {
		if _, errItem := convertItem(item, config.DefaultWebTextErrorStatus, imgs); errItem != nil {
			return 0, false
		}
	}
	return len(imgs.seen), true
}

func init() {
	cliproxyexecutor.SetWebTextImagePlanner(func(alias, source string, original []byte) ImagePlan {
		state.mu.Lock()
		cfg := state.cfg
		state.mu.Unlock()
		return PlanImages(cfg, alias, source, original)
	})
}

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

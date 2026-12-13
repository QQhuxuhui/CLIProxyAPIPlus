package webtext

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/runtime/executor/webimage"
)

func testImageURL(t *testing.T, shade uint8) string {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 4, 3))
	img.Set(0, 0, color.RGBA{shade, 0, 0, 255})
	var buf bytes.Buffer
	if errEncode := png.Encode(&buf, img); errEncode != nil {
		t.Fatal(errEncode)
	}
	return "data:image/png;base64," + base64.StdEncoding.EncodeToString(buf.Bytes())
}

func imageBody(urls ...string) []byte {
	var parts []string
	for _, u := range urls {
		parts = append(parts, fmt.Sprintf(`{"type":"input_image","image_url":%q}`, u))
	}
	parts = append(parts, `{"type":"input_text","text":"what is this?"}`)
	return []byte(`{"model":"web-gpt","input":[{"type":"message","role":"user","content":[` + strings.Join(parts, ",") + `]}]}`)
}

func wantUnsupportedInput(t *testing.T, err error) {
	t.Helper()
	var gw *GatewayError
	if !errors.As(err, &gw) || gw.Code != CodeUnsupportedInput {
		t.Fatalf("want unsupported_input, got %v", err)
	}
}

func TestImagesRejectedWhenOff(t *testing.T) {
	body := imageBody(testImageURL(t, 1))
	wantUnsupportedInput(t, ValidateOriginal(formatResponses, body, 529))
	_, errBuild := Build(BuildOptions{SourceFormat: formatResponses, Body: body, GatewayStatus: 529})
	wantUnsupportedInput(t, errBuild)
}

func TestImagesCollectedAndAttachedToLastUserMessage(t *testing.T) {
	a, b := testImageURL(t, 1), testImageURL(t, 2)
	body := imageBody(a, b, a) // the repeated image counts once
	if errValidate := ValidateOriginalWithImages(formatResponses, body, 529, 2); errValidate != nil {
		t.Fatal(errValidate)
	}
	req, errBuild := Build(BuildOptions{SourceFormat: formatResponses, Body: body, GatewayStatus: 529, MaxImages: 2})
	if errBuild != nil {
		t.Fatal(errBuild)
	}
	if len(req.Images) != 2 || req.Images[0].Width != 4 || req.Images[0].Height != 3 || req.Images[0].MIMEType != "image/png" {
		t.Fatalf("images = %+v", req.Images)
	}
	refs := []webimage.UploadedRef{{Part: map[string]any{"asset_pointer": "p1"}, Attachment: map[string]any{"id": "f1"}}, {Part: map[string]any{"asset_pointer": "p2"}, Attachment: map[string]any{"id": "f2"}}}
	msgs := req.WebMessages(refs...)
	last := msgs[len(msgs)-1]
	content := last["content"].(map[string]any)
	parts := content["parts"].([]any)
	if content["content_type"] != "multimodal_text" || len(parts) != 3 {
		t.Fatalf("content = %+v", content)
	}
	text, _ := parts[2].(string)
	if !strings.Contains(text, "[Image #1]\n[Image #2]\n[Image #1]\nwhat is this?") {
		t.Fatalf("text = %q", text)
	}
	if got := len(last["metadata"].(map[string]any)["attachments"].([]any)); got != 2 {
		t.Fatalf("attachments = %d", got)
	}
	// Without uploads the messages stay plain text.
	if plain := req.WebMessages(); plain[len(plain)-1]["content"].(map[string]any)["content_type"] != "text" {
		t.Fatal("plain message expected")
	}
}

func TestImagesOverLimitAndUnsupportedForms(t *testing.T) {
	a, b := testImageURL(t, 1), testImageURL(t, 2)
	wantUnsupportedInput(t, ValidateOriginalWithImages(formatResponses, imageBody(a, b), 529, 1))
	_, errBuild := Build(BuildOptions{SourceFormat: formatResponses, Body: imageBody(a, b), GatewayStatus: 529, MaxImages: 1})
	wantUnsupportedInput(t, errBuild)
	for _, bad := range []string{"https://example.com/a.png", "data:image/png;base64,!!!", "data:image/png;base64," + base64.StdEncoding.EncodeToString([]byte("not an image")), ""} {
		_, errBad := Build(BuildOptions{SourceFormat: formatResponses, Body: imageBody(bad), GatewayStatus: 529, MaxImages: 3})
		wantUnsupportedInput(t, errBad)
	}
	// Chat images pass the original check when enabled and are rejected when off.
	chat := []byte(`{"messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"` + a + `"}}]}]}`)
	wantUnsupportedInput(t, ValidateOriginal(formatOpenAI, chat, 529))
	if errChat := ValidateOriginalWithImages(formatOpenAI, chat, 529, 1); errChat != nil {
		t.Fatal(errChat)
	}
}

func TestClientTextsKeepsImagePlaceholders(t *testing.T) {
	public, _, errTexts := ClientTexts(imageBody(testImageURL(t, 1)), formatResponses, nil, 529)
	if errTexts != nil || !strings.Contains(strings.Join(public, "\n"), "[Image #1]") {
		t.Fatalf("public = %v err = %v", public, errTexts)
	}
}

func TestUploadBlockExpires(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	key := "acct-upload-block-test"
	t.Cleanup(func() { uploadBlocks.Delete(key) })
	if uploadBlocked(key, now) {
		t.Fatal("unexpected block")
	}
	blockUploads(key, now)
	if !uploadBlocked(key, now.Add(uploadBlockDuration-time.Second)) {
		t.Fatal("block expected")
	}
	if uploadBlocked(key, now.Add(uploadBlockDuration)) {
		t.Fatal("block must expire")
	}
}

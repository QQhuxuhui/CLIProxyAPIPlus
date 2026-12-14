package config

import (
	"strings"
	"testing"
)

func TestWebTextZipDefaultsAndLimits(t *testing.T) {
	ptr := func(v int) *int { return &v }
	var unset WebTextConfig
	if unset.EffectiveZipMaxImages() != 300 || unset.EffectiveZipMaxBytes() != 50<<20 {
		t.Fatalf("defaults = %d / %d", unset.EffectiveZipMaxImages(), unset.EffectiveZipMaxBytes())
	}
	if unset.ZipImagesEnabled() {
		t.Fatal("zip needs inline images to be on")
	}
	cases := []struct {
		cfg     WebTextConfig
		images  int
		bytes   int
		enabled bool
		warn    string
	}{
		{WebTextConfig{MaxImages: 3}, 300, 50 << 20, true, ""},
		{WebTextConfig{MaxImages: 20}, 300, 50 << 20, true, ""},
		{WebTextConfig{MaxImages: 3, ZipMaxImages: ptr(0)}, 0, 50 << 20, false, ""},
		{WebTextConfig{MaxImages: 3, ZipMaxImages: ptr(3)}, 3, 50 << 20, false, ""},
		{WebTextConfig{MaxImages: 3, ZipMaxImages: ptr(1000), ZipMaxSizeMB: ptr(200)}, 1000, 200 << 20, true, ""},
		{WebTextConfig{MaxImages: 3, ZipMaxImages: ptr(1001)}, 300, 50 << 20, true, "zip-max-images"},
		{WebTextConfig{MaxImages: 3, ZipMaxImages: ptr(-1)}, 300, 50 << 20, true, "zip-max-images"},
		{WebTextConfig{MaxImages: 3, ZipMaxSizeMB: ptr(0)}, 300, 50 << 20, true, "zip-max-size-mb"},
		{WebTextConfig{MaxImages: 3, ZipMaxSizeMB: ptr(201)}, 300, 50 << 20, true, "zip-max-size-mb"},
	}
	for i, tc := range cases {
		// The effective values hold before and after Normalize.
		for pass := 0; pass < 2; pass++ {
			if tc.cfg.EffectiveZipMaxImages() != tc.images || tc.cfg.EffectiveZipMaxBytes() != tc.bytes || tc.cfg.ZipImagesEnabled() != tc.enabled {
				t.Fatalf("case %d pass %d: %d / %d / %t", i, pass, tc.cfg.EffectiveZipMaxImages(), tc.cfg.EffectiveZipMaxBytes(), tc.cfg.ZipImagesEnabled())
			}
			source := tc.cfg.ZipMaxImages
			warnings := strings.Join(tc.cfg.Normalize(), "\n")
			if pass == 0 && (tc.warn == "") != !strings.Contains(warnings, "zip-max") {
				t.Fatalf("case %d: warnings = %q", i, warnings)
			}
			if pass == 0 && tc.warn != "" && !strings.Contains(warnings, tc.warn) {
				t.Fatalf("case %d: warnings = %q", i, warnings)
			}
			if pass == 0 && source != nil && source == tc.cfg.ZipMaxImages {
				t.Fatalf("case %d: Normalize must not share the pointer", i)
			}
		}
	}
}

func TestWebTextZipConfigInDocumentAndETag(t *testing.T) {
	ptr := func(v int) *int { return &v }
	base := WebTextConfig{Enabled: true, MaxImages: 3}
	doc := string(WebTextConfigJSON(base))
	if !strings.Contains(doc, `"zip-max-images":300`) || !strings.Contains(doc, `"zip-max-size-mb":50`) {
		t.Fatalf("document = %s", doc)
	}
	// An explicit default equals the unset value; a change moves the etag.
	explicit := base
	explicit.ZipMaxImages, explicit.ZipMaxSizeMB = ptr(300), ptr(50)
	if WebTextConfigETag(base) != WebTextConfigETag(explicit) {
		t.Fatal("explicit defaults must not change the etag")
	}
	off := base
	off.ZipMaxImages = ptr(0)
	bigger := base
	bigger.ZipMaxSizeMB = ptr(80)
	if WebTextConfigETag(base) == WebTextConfigETag(off) || WebTextConfigETag(base) == WebTextConfigETag(bigger) {
		t.Fatal("zip settings must be part of the etag")
	}
}

func TestWebTextZipKeysAreKnown(t *testing.T) {
	parsed, errParse := ParseWebTextSubtree([]byte("web-text:\n  enabled: true\n  max-images: 3\n  zip-max-images: 120\n  zip-max-size-mb: 20\n  models: []\n"))
	if errParse != nil {
		t.Fatal(errParse)
	}
	if parsed.EffectiveZipMaxImages() != 120 || parsed.EffectiveZipMaxBytes() != 20<<20 {
		t.Fatalf("parsed = %+v", parsed)
	}
}

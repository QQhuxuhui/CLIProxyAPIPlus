package management

import (
	"strings"
	"testing"
)

// An older panel omits the zip fields: the values on disk are kept. An
// explicit value, including 0, is submitted.
func TestDecodeWebTextConfigRequestZipFields(t *testing.T) {
	omitted, errOmitted := decodeWebTextConfigRequest(strings.NewReader(`{"enabled":true,"models":[]}`))
	if errOmitted != nil {
		t.Fatal(errOmitted)
	}
	if !omitted.keepZipMaxImages || !omitted.keepZipMaxSizeMB || omitted.ZipMaxImages != nil || omitted.ZipMaxSizeMB != nil {
		t.Fatalf("omitted = %+v", omitted)
	}
	given, errGiven := decodeWebTextConfigRequest(strings.NewReader(`{"enabled":true,"models":[],"zip-max-images":0,"zip-max-size-mb":80}`))
	if errGiven != nil {
		t.Fatal(errGiven)
	}
	if given.keepZipMaxImages || given.keepZipMaxSizeMB || given.ZipMaxImages == nil || *given.ZipMaxImages != 0 || given.ZipMaxSizeMB == nil || *given.ZipMaxSizeMB != 80 {
		t.Fatalf("given = %+v", given)
	}
	normalized := given.WebTextConfig
	if warnings := normalized.Normalize(); len(warnings) != 0 {
		t.Fatalf("warnings = %v", warnings)
	}
	invalid, _ := decodeWebTextConfigRequest(strings.NewReader(`{"enabled":true,"models":[],"zip-max-images":5000}`))
	rejected := invalid.WebTextConfig
	if warnings := rejected.Normalize(); len(warnings) == 0 {
		t.Fatal("an out of range value must be reported, so the PUT is refused")
	}
}

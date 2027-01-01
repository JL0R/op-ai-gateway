package wlrt

import (
	"strings"
	"testing"
)

// TestDocumentImageFieldsOmittedWhenEmpty pins that a document without image
// fields parses to nil slices and re-marshals without their keys, so an agent
// without the image feature sees a byte-identical document.
func TestDocumentImageFieldsOmittedWhenEmpty(t *testing.T) {
	doc, err := parseDocument([]byte(`{"etag":"e","router_port":1,"router_token":"t","containers":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	if doc.HeldImages != nil || doc.ImageNames != nil {
		t.Fatalf("held %v names %v, want nil", doc.HeldImages, doc.ImageNames)
	}
	raw, err := marshalDocument(doc)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"held_images", "image_names"} {
		if strings.Contains(string(raw), key) {
			t.Errorf("%s has %s", raw, key)
		}
	}
	doc, err = parseDocument([]byte(`{"etag":"e","containers":[],"held_images":[{"image":"i","reason":"next"}],"image_names":["a"]}`))
	if err != nil || len(doc.HeldImages) != 1 || doc.HeldImages[0] != (HeldImage{Image: "i", Reason: "next"}) || doc.ImageNames[0] != "a" {
		t.Fatalf("doc = %+v, %v", doc, err)
	}
	raw, _ = marshalDocument(doc)
	if !strings.Contains(string(raw), `"held_images":[{"image":"i","reason":"next"}]`) || !strings.Contains(string(raw), `"image_names":["a"]`) {
		t.Errorf("marshal = %s", raw)
	}
}

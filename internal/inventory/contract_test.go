package inventory

import (
	"os"
	"testing"
)

// TestSampleDecodes pins the document format: the sample must decode under the
// current schema with unknown fields rejected. Bump SchemaVersion and the
// sample together when a field changes.
func TestSampleDecodes(t *testing.T) {
	b, err := os.ReadFile("testdata/sample-inventory.json")
	if err != nil {
		t.Fatal(err)
	}
	inv, err := Decode(b)
	if err != nil {
		t.Fatalf("sample no longer decodes: %v", err)
	}
	if inv.SchemaVersion != SchemaVersion {
		t.Fatalf("sample schema %q, code schema %q", inv.SchemaVersion, SchemaVersion)
	}
}

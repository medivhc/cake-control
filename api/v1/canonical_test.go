package apiv1

import (
	"errors"
	"math"
	"strings"
	"testing"
)

func TestCanonicalDocumentIsStableAndKeyOrdered(t *testing.T) {
	doc := Document{
		APIVersion: APIVersion,
		ID:         "home",
		Name:       "home",
		Links: []LinkPolicy{{
			Link:      "wan0",
			Direction: DirIngress,
			Rate:      RatePolicy{MinBps: 8, MaxBps: 1000, InitialBps: 100, Autorate: "off"},
			Shaper:    ShaperPolicy{TinMode: "diffserv4", FlowMode: "triple"},
		}},
	}
	a, err := CanonicalDocument(doc)
	if err != nil {
		t.Fatal(err)
	}
	b, err := CanonicalDocument(doc)
	if err != nil {
		t.Fatal(err)
	}
	if string(a) != string(b) {
		t.Fatalf("canonical output is not stable:\n%s\n%s", a, b)
	}
	// Keys are sorted by JSON name, not struct order: apiVersion < defaults < id < links.
	if !strings.HasPrefix(string(a), `{"apiVersion":"cake-control/v1","defaults":{`) {
		t.Fatalf("unexpected key order: %s", a)
	}
	if strings.Index(string(a), `"id":"home"`) > strings.Index(string(a), `"links":`) {
		t.Fatalf("id should sort before links: %s", a)
	}
	if strings.Contains(string(a), " ") {
		t.Fatalf("canonical output contains whitespace: %s", a)
	}
}

func TestCanonicalJSONHandlesFloats(t *testing.T) {
	if _, err := CanonicalJSON(map[string]float64{"x": 1.5}); err != nil {
		t.Fatalf("finite float should encode: %v", err)
	}
	if _, err := CanonicalJSON(map[string]float64{"x": math.NaN()}); err == nil {
		t.Fatal("NaN should be rejected")
	}
}

func TestDecodeDocumentRejectsDuplicateKeys(t *testing.T) {
	_, err := DecodeDocument([]byte(`{"apiVersion":"cake-control/v1","id":"a","id":"b"}`))
	if err == nil || !strings.Contains(err.Error(), "duplicate object key") {
		t.Fatalf("err = %v, want duplicate key error", err)
	}
}

func TestDecodeDocumentRejectsOversize(t *testing.T) {
	data := []byte(`{"apiVersion":"` + strings.Repeat("x", MaxDocumentBytes) + `"}`)
	_, err := DecodeDocument(data)
	if !errors.Is(err, ErrDocumentTooLarge) {
		t.Fatalf("err = %v, want ErrDocumentTooLarge", err)
	}
}

func TestDecodeDocumentRejectsTrailingValue(t *testing.T) {
	_, err := DecodeDocument([]byte(`{"apiVersion":"cake-control/v1"} {}`))
	if err == nil {
		t.Fatal("trailing value should be rejected")
	}
}

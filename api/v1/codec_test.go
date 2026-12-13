package apiv1

import (
	"errors"
	"testing"
)

func TestDecodeDocumentRejectsEmptyInput(t *testing.T) {
	if _, err := DecodeDocument(nil); !errors.Is(err, ErrEmptyDocument) {
		t.Fatalf("err = %v, want ErrEmptyDocument", err)
	}
}

func TestDocumentRoundTrip(t *testing.T) {
	in := Document{APIVersion: APIVersion, ID: "home", Name: "home"}
	data, err := EncodeDocument(in)
	if err != nil {
		t.Fatal(err)
	}
	out, err := DecodeDocument(data)
	if err != nil {
		t.Fatal(err)
	}
	if out.APIVersion != APIVersion || out.ID != "home" {
		t.Fatalf("round trip = %+v", out)
	}
}

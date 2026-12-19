package promptfilter

import (
	"encoding/json"
	"testing"
)

func TestAdaptiveReviewTrustedIgnoreR18ConfigRoundTrip(t *testing.T) {
	cfg := DefaultAdvancedConfig()
	if cfg.AdaptiveReview.TrustedIgnoreR18 {
		t.Fatal("trusted_ignore_r18 must default to false")
	}

	document, err := ParseAdvancedConfigDocument(`{"adaptive_review":{"enabled":true,"trusted_ignore_r18":true}}`)
	if err != nil {
		t.Fatalf("ParseAdvancedConfigDocument: %v", err)
	}
	if !document.Effective.AdaptiveReview.TrustedIgnoreR18 {
		t.Fatal("trusted_ignore_r18 was not parsed into the effective config")
	}
	var persisted map[string]any
	if err := json.Unmarshal([]byte(document.Raw), &persisted); err != nil {
		t.Fatalf("unmarshal raw document: %v", err)
	}
	adaptive, _ := persisted["adaptive_review"].(map[string]any)
	if adaptive["trusted_ignore_r18"] != true {
		t.Fatalf("trusted_ignore_r18 missing from persisted document: %s", document.Raw)
	}

	merged, err := MergeAdvancedConfigDocument(document.Raw, `{"adaptive_review":{"trusted_ignore_r18":false}}`)
	if err != nil {
		t.Fatalf("MergeAdvancedConfigDocument: %v", err)
	}
	if merged.Effective.AdaptiveReview.TrustedIgnoreR18 {
		t.Fatal("trusted_ignore_r18=false patch did not clear the effective setting")
	}
	if err := json.Unmarshal([]byte(merged.Raw), &persisted); err != nil {
		t.Fatalf("unmarshal merged document: %v", err)
	}
	adaptive, _ = persisted["adaptive_review"].(map[string]any)
	if adaptive["trusted_ignore_r18"] != false {
		t.Fatalf("trusted_ignore_r18=false patch not persisted: %s", merged.Raw)
	}
}

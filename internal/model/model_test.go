package model

import "testing"

func TestBuildIndexText(t *testing.T) {
	tests := []struct {
		name    string
		title   string
		heading string
		text    string
		want    string
	}{
		{
			name:    "title heading and body",
			title:   "Vela Architecture",
			heading: "Sync > Coalescing",
			text:    "Wait for a pass started after arrival.",
			want:    "Vela Architecture › Sync > Coalescing\nWait for a pass started after arrival.",
		},
		{
			name:    "heading equals title avoids duplication",
			title:   "Vela Architecture",
			heading: "Vela Architecture",
			text:    "Overview text",
			want:    "Vela Architecture\nOverview text",
		},
		{
			name:    "no heading",
			title:   "Note",
			heading: "",
			text:    "Body",
			want:    "Note\nBody",
		},
		{
			name:    "only body",
			title:   "",
			heading: "",
			text:    "Raw text",
			want:    "Raw text",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := BuildIndexText(tc.title, tc.heading, tc.text); got != tc.want {
				t.Fatalf("BuildIndexText() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestEmbeddingCacheKeyChangesWithPrefixOrFingerprint(t *testing.T) {
	textA := BuildIndexText("Title A", "Sec 1", "Same body")
	textB := BuildIndexText("Title B", "Sec 1", "Same body")

	k1 := EmbeddingCacheKey(textA, "qwen3-0.6b-q8")
	k2 := EmbeddingCacheKey(textB, "qwen3-0.6b-q8")
	k3 := EmbeddingCacheKey(textA, "qwen3-0.6b-fp16")

	if k1 == k2 {
		t.Fatal("expected cache key to change when title/heading prefix changes")
	}
	if k1 == k3 {
		t.Fatal("expected cache key to change when embedder fingerprint changes")
	}
}

package handles

import "testing"

func TestHideRuleBlocks(t *testing.T) {
	tests := []struct {
		name string
		hide string
		file string
		want bool
	}{
		{"matching rule", `^secret\.txt$`, "secret.txt", true},
		{"non-matching rule", `^secret\.txt$`, "public.txt", false},
		{"invalid rule fails closed", `[`, "public.txt", true},
		{"invalid rule among valid ones fails closed", "nomatch\n[", "public.txt", true},
		{"second rule matches", "nomatch\n^public", "public.txt", true},
		{"empty hide blocks nothing", "", "public.txt", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := hideRuleBlocks(tt.hide, tt.file); got != tt.want {
				t.Fatalf("hideRuleBlocks(%q, %q) = %v, want %v", tt.hide, tt.file, got, tt.want)
			}
		})
	}
}

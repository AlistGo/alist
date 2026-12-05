package fs

import "testing"

func TestCacheFullProgress(t *testing.T) {
	tests := []struct {
		name             string
		cur, size, total int64
		p                float64
		want             float64
	}{
		{"single part half cached", 0, 100, 100, 50, 50},
		{"single part fully cached", 0, 100, 100, 100, 100},
		{"second part started", 100, 300, 400, 0, 25},
		{"second part half cached", 100, 300, 400, 50, 62.5},
		{"last part fully cached", 100, 300, 400, 100, 100},
	}
	for _, tt := range tests {
		if got := cacheFullProgress(tt.cur, tt.size, tt.total, tt.p); got != tt.want {
			t.Errorf("%s: cacheFullProgress(%d, %d, %d, %v) = %v, want %v",
				tt.name, tt.cur, tt.size, tt.total, tt.p, got, tt.want)
		}
	}
}

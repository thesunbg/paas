package model

import "testing"

func TestVolumeValidName(t *testing.T) {
	for name, want := range map[string]bool{
		"data": true, "my data": true, ".n8n": true, "a.b": true,
		"": false, ".": false, "..": false, "a/b": false, "/": false, "a..b": false, `a\b`: false, "a\x00": false,
	} {
		if got := (Volume{Name: name}).ValidName(); got != want {
			t.Errorf("%q: %v", name, got)
		}
	}
}

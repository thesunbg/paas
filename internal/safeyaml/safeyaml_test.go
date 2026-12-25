package safeyaml

import (
	"fmt"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestUnmarshal(t *testing.T) {
	var out struct {
		Services map[string]struct {
			Image       string            `yaml:"image"`
			Environment map[string]string `yaml:"environment"`
		} `yaml:"services"`
	}
	good := "x-env: &env {A: one, B: two}\nx-b: &b\n  image: base\nservices:\n  web:\n    <<: *b\n    environment:\n      <<: *env\n      B: three\n  api: *b\n"
	if err := Unmarshal([]byte(good), &out); err != nil {
		t.Fatal(err)
	}
	if w := out.Services["web"]; w.Image != "base" || w.Environment["A"] != "one" || w.Environment["B"] != "three" || out.Services["api"].Image != "base" {
		t.Errorf("decoded %+v", out)
	}
	for _, s := range []string{"", "# only a comment\n"} {
		if err := Unmarshal([]byte(s), &out); err != nil {
			t.Errorf("%q: %v", s, err)
		}
	}
}

func TestUnmarshalRefusesAttacks(t *testing.T) {
	var services strings.Builder
	services.WriteString("x-b: &b {environment: {")
	for i := range 900 {
		fmt.Fprintf(&services, "k%d: v, ", i)
	}
	services.WriteString("}}\nservices:\n")
	for i := range 900 {
		fmt.Fprintf(&services, "  s%d: {<<: *b}\n", i)
	}
	laughs := "a0: &a0 [x, x, x, x, x, x, x, x, x, x]\n"
	for i := 1; i < 12; i++ {
		laughs += fmt.Sprintf("a%d: &a%d [%s]\n", i, i, strings.TrimSuffix(strings.Repeat(fmt.Sprintf("*a%d, ", i-1), 10), ", "))
	}
	for name, doc := range map[string]string{
		"merge with a collection as key": "{[a]: b, <<: {c: d}}",
		"collection as key":              "? {a: b}\n: c\n",
		"alias to a collection as key":   "a: &a [x]\n*a : b\n",
		"repeated keys":                  "{" + strings.Repeat("a,", 100_000) + "}",
		"a repeated key":                 "a: 1\na: 2\n",
		"many keys": "{" + func() string {
			var b strings.Builder
			for i := range 20_000 {
				fmt.Fprintf(&b, "a%d,", i)
			}
			return b.String()
		}() + "}",
		"merged into every service": services.String(),
		"billion laughs":            laughs,
		"self reference":            "a: &a [*a]\n",
		"long text repeated":        "a: &a " + strings.Repeat("x", 100_000) + "\nb: [" + strings.Repeat("*a, ", 5000) + "]\n",
		"too large":                 strings.Repeat("#", MaxSize+1),
	} {
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		start := time.Now()
		var out map[string]any
		if err := Unmarshal([]byte(doc), &out); err == nil {
			t.Errorf("%s: accepted", name)
		}
		runtime.ReadMemStats(&after)
		if mb := (after.TotalAlloc - before.TotalAlloc) >> 20; mb > 200 || time.Since(start) > 5*time.Second {
			t.Errorf("%s: cost %d MB, %s", name, mb, time.Since(start))
		}
	}
}

package main

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRun_RefusesWhatItCannotRun(t *testing.T) {
	dir := t.TempDir()
	bad := filepath.Join(dir, "bad.yaml")
	if err := os.WriteFile(bad, []byte("name: x\nbogus: 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cases := map[string]struct {
		args []string
		want string
	}{
		"the llm brain":      {[]string{"--brain=llm", "--scenario=x.yaml"}, "not built"},
		"no scenario":        {[]string{"--brain=script"}, "--scenario"},
		"a missing file":     {[]string{"--scenario=" + filepath.Join(dir, "nope.yaml")}, "nope.yaml"},
		"an invalid file":    {[]string{"--scenario=" + bad}, "bogus"},
		"an unknown flag":    {[]string{"--wat"}, "wat"},
		"an unknown brain":   {[]string{"--brain=magic", "--scenario=x.yaml"}, "magic"},
		"positional garbage": {[]string{"--scenario=x.yaml", "extra"}, "extra"},
	}
	for name, c := range cases {
		err := run(context.Background(), c.args, func(string) string { return "" }, io.Discard)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: error = %v, want one mentioning %q", name, err, c.want)
		}
	}
}

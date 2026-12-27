package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLinksOfThisProject(t *testing.T) {
	problems, count, err := check("../..")
	if err != nil || count < 100 {
		t.Fatalf("%d links, %v", count, err)
	}
	for _, problem := range problems {
		t.Error(problem)
	}
}

func TestWhatLeadsNowhere(t *testing.T) {
	root := t.TempDir()
	write := func(name, text string) {
		if err := os.WriteFile(filepath.Join(root, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("a.md", "# The `one`, [and](b.md) more!\n## Same\n## Same\n[1](#the-one-and-more) [2](b.md#there) [3](#same-1) ![4](a.md)\n"+
		"[x](b.md#not) [y](c.md) [z](../..) `[code](d.md)`\n```\n[in code](e.md)\n# No heading\n```\n[w](#no-heading) [web](https://example.com/x.md#y)\n")
	write("b.md", "### There\n")
	problems, count, err := check(root)
	if err != nil || count != 9 || len(problems) != 4 {
		t.Fatalf("%d links, %v: %s", count, err, strings.Join(problems, "\n"))
	}
}

// Command links checks that every link between the documents leads somewhere: to a file that
// is there, below this directory, and to a heading that is in it.
//
//	go run ./scripts/links
package main

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"unicode"
)

func main() {
	problems, count, err := check(".")
	if err != nil {
		fmt.Fprintln(os.Stderr, "links:", err)
		os.Exit(1)
	}
	for _, problem := range problems {
		fmt.Println(problem)
	}
	if len(problems) > 0 {
		fmt.Printf("%d of %d links lead nowhere\n", len(problems), count)
		os.Exit(1)
	}
	fmt.Printf("%d links lead somewhere\n", count)
}

var (
	link  = regexp.MustCompile(`!?\[(?:[^\[\]]|\[[^\]]*\])*\]\(([^)\s]+)(?:\s+"[^"]*")?\)`)
	image = regexp.MustCompile(`(?:src|srcset|href)="([^"]+)"`)
	code  = regexp.MustCompile("`[^`]*`")
)

func check(root string) (problems []string, count int, err error) {
	headings := map[string]map[string]bool{}
	of := func(name string) map[string]bool {
		if headings[name] == nil {
			raw, _ := os.ReadFile(name)
			headings[name] = anchors(string(raw))
		}
		return headings[name]
	}
	err = filepath.WalkDir(root, func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() && entry.Name() == ".git" {
			return filepath.SkipDir
		}
		if entry.IsDir() || filepath.Ext(name) != ".md" {
			return nil
		}
		raw, err := os.ReadFile(name)
		if err != nil {
			return err
		}
		for number, line := range prose(string(raw)) {
			line = code.ReplaceAllString(line, "`x`")
			for _, match := range append(link.FindAllStringSubmatch(line, -1), image.FindAllStringSubmatch(line, -1)...) {
				target := match[1]
				if strings.Contains(target, "://") || strings.HasPrefix(target, "mailto:") {
					continue
				}
				count++
				path, heading, _ := strings.Cut(target, "#")
				file := name
				if path != "" {
					file = filepath.Join(filepath.Dir(name), path)
				}
				wrong := ""
				if _, err := os.Stat(file); err != nil {
					wrong = "is not there"
				} else if outside, err := filepath.Rel(root, file); err != nil || strings.HasPrefix(outside, "..") {
					wrong = "is outside of the project"
				} else if heading != "" && filepath.Ext(file) == ".md" && !of(file)[heading] {
					wrong = "has no such heading"
				}
				if wrong != "" {
					problems = append(problems, fmt.Sprintf("%s:%d: %s %s", name, number+1, target, wrong))
				}
			}
		}
		return nil
	})
	return problems, count, err
}

// prose is a document line by line, with those of code blocks left empty.
func prose(text string) []string {
	lines := strings.Split(text, "\n")
	fence := ""
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		mark := ""
		for _, each := range []string{"```", "~~~"} {
			if strings.HasPrefix(trimmed, each) {
				mark = each
			}
		}
		switch {
		case fence == "" && mark != "":
			fence, lines[i] = mark, ""
		case fence != "":
			if mark == fence {
				fence = ""
			}
			lines[i] = ""
		}
	}
	return lines
}

var heading = regexp.MustCompile(`^#{1,6}\s+(.*?)\s*#*$`)

// anchors are the names that GitHub gives to headings.
func anchors(text string) map[string]bool {
	found, seen := map[string]bool{}, map[string]int{}
	for _, line := range prose(text) {
		match := heading.FindStringSubmatch(line)
		if match == nil {
			continue
		}
		title := link.ReplaceAllStringFunc(match[1], func(each string) string {
			return each[strings.Index(each, "[")+1 : strings.LastIndex(each, "](")]
		})
		var name strings.Builder
		for _, r := range strings.ToLower(title) {
			switch {
			case unicode.IsLetter(r), unicode.IsDigit(r), r == '-', r == '_':
				name.WriteRune(r)
			case r == ' ':
				name.WriteByte('-')
			}
		}
		anchor := name.String()
		if n := seen[anchor]; n > 0 {
			found[fmt.Sprintf("%s-%d", anchor, n)] = true
		}
		seen[anchor]++
		found[anchor] = true
	}
	return found
}

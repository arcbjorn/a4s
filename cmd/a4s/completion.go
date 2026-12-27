package main

import (
	"bytes"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// completeWord is how a shell asks what can come next. It is no command for a person.
const completeWord = "__complete"

var shells = map[string]string{
	"bash": `_a4s() {
	local IFS=$'\n'
	COMPREPLY=($(compgen -W "$(a4s __complete "${COMP_WORDS[@]:1:COMP_CWORD}" 2>/dev/null)" -- "${COMP_WORDS[COMP_CWORD]}"))
	[ -n "$COMPREPLY" ] || compopt -o default
}
complete -F _a4s a4s
`,
	"zsh": `#compdef a4s
_a4s() {
	local -a words_
	words_=("${(@f)$(a4s __complete "${(@)words[2,CURRENT]}" 2>/dev/null)}")
	[[ -n "$words_" ]] && compadd -a words_ || _files
}
compdef _a4s a4s
`,
	"fish": `complete -c a4s -a '(a4s __complete (commandline -opc)[2..] (commandline -ct) 2>/dev/null)'
`,
}

func (c *cli) completion(args []string) error {
	if len(args) != 1 || shells[args[0]] == "" {
		return errors.New("name the shell: a4s completion bash, zsh or fish")
	}
	fmt.Fprint(c.stdout, shells[args[0]])
	return nil
}

// second are the words that some commands need before their flags.
var second = map[string][]string{
	"update":     {"check", "plan", "apply", "rollback", "fetch", "run", "verify"},
	"recovery":   {"create", "send", "receive", "fetch", "verify", "restore"},
	"keys":       {"init", "rotate", "retire", "list"},
	"completion": {"bash", "zsh", "fish"},
}

var flagLine = regexp.MustCompile(`(?m)^  -([a-z][a-z0-9-]*)`)

// complete prints what can stand where the last word is. The words before it are not
// carried out: a command that is asked for help reads its flags and does nothing else.
func (c *cli) complete(words []string) error {
	say := func(all []string, begin string) {
		for _, each := range all {
			if strings.HasPrefix(each, begin) {
				fmt.Fprintln(c.stdout, each)
			}
		}
	}
	if len(words) < 2 || words[0] == "help" {
		var names []string
		for _, group := range groups() {
			for _, each := range group.commands {
				names = append(names, each.name)
			}
		}
		slices.Sort(names)
		begin := ""
		if len(words) > 0 {
			begin = words[len(words)-1]
		}
		say(names, begin)
		return nil
	}
	found, known := find(words[0])
	last := words[len(words)-1]
	if !known || found.name == "completion" && len(words) > 2 {
		return nil
	}
	asked := []string{"-h"}
	if more := second[found.name]; more != nil {
		if len(words) == 2 {
			say(more, last)
			return nil
		}
		if !slices.Contains(more, words[1]) {
			return nil
		}
		asked = []string{words[1], "-h"}
	}
	if !strings.HasPrefix(last, "-") {
		return nil // the shell knows files, and nobody here knows goals without asking a server
	}
	var usage bytes.Buffer
	_ = found.run(&cli{stdin: strings.NewReader(""), stdout: &usage, stderr: &usage}, asked)
	var flags []string
	for _, match := range flagLine.FindAllStringSubmatch(usage.String(), -1) {
		flags = append(flags, "--"+match[1])
	}
	say(flags, last)
	return nil
}

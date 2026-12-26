package kube

import "strings"

// kubelet puts variables into the command, the arguments and the environment of a container:
// $(NAME) becomes the value of NAME, $$ becomes a single $, and $(NAME) of a variable that is
// not there stays as it is. a4s does none of that, so it has to be done on the way there and
// has to be kept from happening on the way back.
//
// The rules are those of k8s.io/kubernetes/third_party/forked/golang/expansion.

// expand replaces the references in a text. The lookup returns false for a variable that is
// not there.
func expand(text string, lookup func(string) (string, bool)) string {
	var out strings.Builder
	for i := 0; i < len(text); i++ {
		if text[i] != '$' || i+1 == len(text) {
			out.WriteByte(text[i])
			continue
		}
		i++
		switch text[i] {
		case '$':
			out.WriteByte('$')
		case '(':
			end := strings.IndexByte(text[i:], ')')
			if end < 0 {
				out.WriteString("$(")
				continue
			}
			name := text[i+1 : i+end]
			if value, known := lookup(name); known {
				out.WriteString(value)
			} else {
				out.WriteString("$(" + name + ")")
			}
			i += end
		default:
			out.WriteByte('$')
			out.WriteByte(text[i])
		}
	}
	return out.String()
}

// escape writes a text so that kubelet makes the same text of it again.
func escape(text string) string {
	var out strings.Builder
	for i := range len(text) {
		out.WriteByte(text[i])
		if text[i] == '$' && i+1 < len(text) && (text[i+1] == '$' || text[i+1] == '(') {
			out.WriteByte('$')
		}
	}
	return out.String()
}

func escapeAll(texts []string) []string {
	if texts == nil {
		return nil
	}
	escaped := make([]string, len(texts))
	for i, text := range texts {
		escaped[i] = escape(text)
	}
	return escaped
}

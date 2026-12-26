package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/arcbjorn/a4s/control"
	"github.com/arcbjorn/a4s/internal/fsutil"
	"github.com/arcbjorn/a4s/kube"
	"github.com/arcbjorn/a4s/source"
)

// pairs is an option like NAME=VALUE that can be given more than once.
type pairs map[string]string

func (p pairs) String() string { return "" }

func (p pairs) Set(text string) error {
	name, value, given := strings.Cut(text, "=")
	if !given || name == "" || value == "" {
		return fmt.Errorf("it has to look like NAME=VALUE")
	}
	if _, twice := p[name]; twice {
		return fmt.Errorf("%s is given twice", name)
	}
	p[name] = value
	return nil
}

// paths is an option that can be given more than once.
type paths []string

func (p *paths) String() string { return strings.Join(*p, ",") }

func (p *paths) Set(path string) error {
	*p = append(*p, path)
	return nil
}

// convert reads the options, converts, and writes the result.
func (c *cli) convert(args []string) error {
	flags := flag.NewFlagSet("a4s convert", flag.ContinueOnError)
	flags.SetOutput(c.stderr)
	var files, current paths
	secrets, ids := make(pairs), make(pairs)
	to := flags.String("to", "", "what to make: goals or kubernetes")
	flags.Var(&files, "file", "file or directory to read, or - for stdin; can be given more than once")
	out := flags.String("out", "", "directory to write into, one file for each goal (default: stdout)")
	replace := flags.Bool("replace", false, "write over files that are there already and say something else")
	flags.Var(&current, "onto", "the other side as it is now, if somebody may have changed it; what was changed on both is refused")
	plain := flags.Bool("plain", false, "neither keep the original in the result nor use one that is kept")
	strict := flags.Bool("strict", false, "fail for warnings as well")
	jsonOutput := flags.Bool("json", false, "write the findings as JSON to stderr")
	var options kube.Options
	flags.StringVar(&options.Namespace, "namespace", "", "namespace of objects that name none, and of goals that name none")
	flags.Var(secrets, "secret", "[NAMESPACE/]NAME=VERSION: the version that a goal names for a Secret; can be given more than once")
	flags.Var(ids, "id", "NAMESPACE/NAME=ID: what to call the goal of an object; can be given more than once")
	skip := flags.String("skip", "", "comma-separated kinds of objects to leave out, such as ResourceQuota")
	scratch := flags.String("scratch-size", "", "size of an emptyDir that names none, such as 64Mi")
	flags.StringVar(&options.RouteNode, "route-node", "", "node whose gateway serves the routes")
	flags.StringVar(&options.IngressNamespace, "ingress-namespace", "", "namespace of the ingress controller, which the network policies then let in")
	flags.StringVar(&options.IngressClass, "ingress-class", "", "class of an Ingress")
	flags.BoolVar(&options.WithoutRoute, "without-route", false, "leave out how an app is reached from outside")
	storage := flags.String("storage", "", "what a claim asks for, such as 10Gi")
	showVersion := flags.Bool("version", false, "print the version")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *showVersion {
		_, err := fmt.Fprintln(c.stdout, "a4s-convert", version, commit, date)
		return err
	}
	if flags.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q; files are given with --file", flags.Arg(0))
	}
	if len(files) == 0 {
		return fmt.Errorf("--file is required")
	}
	options.Secrets, options.IDs, options.Plain = secrets, ids, *plain
	var err error
	if options.ScratchMB, err = mebibytes("scratch-size", *scratch); err != nil {
		return err
	}
	if options.StorageMB, err = mebibytes("storage", *storage); err != nil {
		return err
	}

	var written map[string][]byte
	var findings []kube.Finding
	switch *to {
	case "goals", "a4s":
		written, findings, err = c.toGoals(files, current, splitList(*skip), options)
	case "kubernetes", "k8s":
		written, findings, err = c.toObjects(files, current, options)
	case "":
		return fmt.Errorf("--to is required: goals or kubernetes")
	default:
		return fmt.Errorf("--to must be goals or kubernetes, not %q", *to)
	}
	if err != nil {
		return err
	}
	if err := c.showFindings(findings, *jsonOutput); err != nil {
		return err
	}
	switch failed := count(findings, kube.Refused); {
	case failed > 0:
		return fmt.Errorf("%d things cannot be converted, so nothing was written", failed)
	case *strict && len(findings) > 0:
		return fmt.Errorf("%d things are different on the other side, and with --strict nothing is written then", len(findings))
	case len(written) == 0:
		return fmt.Errorf("there is nothing to convert in it")
	}
	return c.writeConverted(*out, *replace, *to == "goals" || *to == "a4s", written)
}

func mebibytes(name, text string) (int, error) {
	if text == "" {
		return 0, nil
	}
	quantity, err := resource.ParseQuantity(text)
	if err != nil || quantity.Sign() <= 0 {
		return 0, fmt.Errorf("--%s must be a size like 64Mi, not %q", name, text)
	}
	return int((quantity.Value() + 1<<20 - 1) >> 20), nil
}

func count(findings []kube.Finding, level kube.Level) int {
	number := 0
	for _, finding := range findings {
		if finding.Level == level {
			number++
		}
	}
	return number
}

func (c *cli) showFindings(findings []kube.Finding, asJSON bool) error {
	if !asJSON {
		_, err := io.WriteString(c.stderr, kube.Summary(findings))
		return err
	}
	if findings == nil {
		findings = []kube.Finding{}
	}
	encoder := json.NewEncoder(c.stderr)
	encoder.SetIndent("", "  ")
	return encoder.Encode(findings)
}

func (c *cli) toGoals(files, current paths, skip []string, options kube.Options) (map[string][]byte, []kube.Finding, error) {
	objects, findings, err := c.readObjects(files, options.Namespace, skip)
	if err != nil {
		return nil, nil, err
	}
	now, err := c.readGoalDocuments(current)
	if err != nil {
		return nil, nil, err
	}
	goals, more := kube.ToGoals(objects, inlined(now), options)
	if findings = append(findings, more...); kube.Failed(findings) {
		return nil, findings, nil
	}
	written := make(map[string][]byte, len(goals))
	for _, goal := range goals {
		for _, document := range now {
			if document.goal.ID == goal.ID {
				goal, more = kube.Refiled(goal, document.written, document.goal)
				findings = append(findings, more...)
			}
		}
		text, err := kube.Document(goal)
		if err != nil {
			return nil, nil, err
		}
		written[goal.ID+".json"] = text
	}
	return written, findings, nil
}

func (c *cli) toObjects(files, current paths, options kube.Options) (map[string][]byte, []kube.Finding, error) {
	documents, err := c.readGoalDocuments(files)
	if err != nil {
		return nil, nil, err
	}
	now, findings, err := c.readObjects(current, options.Namespace, nil)
	if err != nil {
		return nil, nil, err
	}
	objects, more := kube.ToObjects(inlined(documents), now, options)
	if findings = append(findings, more...); kube.Failed(findings) || len(objects) == 0 {
		return nil, findings, nil
	}
	var text bytes.Buffer
	if err := kube.Write(&text, objects); err != nil {
		return nil, nil, err
	}
	return map[string][]byte{"manifests.yaml": text.Bytes()}, findings, nil
}

// eachFile hands over the content of every file that is meant. In a directory those are the
// files with one of the endings, and an encrypted one among them only as a Secret.
func (c *cli) eachFile(given paths, wanted func(string) bool, take func(name string, content []byte) error) error {
	for _, path := range given {
		if path == "-" {
			content, err := io.ReadAll(c.stdin)
			if err != nil {
				return fmt.Errorf("read stdin: %w", err)
			}
			if err := take("stdin", content); err != nil {
				return fmt.Errorf("stdin: %w", err)
			}
			continue
		}
		info, err := os.Stat(path)
		if err != nil {
			return err
		}
		err = filepath.WalkDir(path, func(name string, entry fs.DirEntry, err error) error {
			if err != nil || entry.IsDir() || info.IsDir() && !wanted(name) {
				return err
			}
			content, err := os.ReadFile(name)
			if err != nil {
				return err
			}
			if err := take(name, content); err != nil {
				return fmt.Errorf("%s: %w", name, err)
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	return nil
}

func (c *cli) readObjects(given paths, namespace string, skip []string) ([]*kube.Object, []kube.Finding, error) {
	// All files are one stream, so that something is found that is in two of them.
	var stream bytes.Buffer
	err := c.eachFile(given, func(name string) bool {
		if base := filepath.Base(name); base == "kustomization.yaml" || base == "kustomization.yml" {
			return false
		}
		return slices.Contains([]string{".yaml", ".yml", ".json"}, strings.ToLower(filepath.Ext(name)))
	}, func(name string, content []byte) error {
		// Read by itself first, so that a mistake is reported with its file.
		if _, _, err := kube.Read(bytes.NewReader(content), namespace, skip); err != nil {
			return err
		}
		stream.WriteString("\n---\n")
		stream.Write(content)
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	return kube.Read(&stream, namespace, skip)
}

// goalDocument is a goal as it is written, and with the files taken in that it names.
type goalDocument struct{ written, goal control.Goal }

func inlined(documents []goalDocument) []control.Goal {
	var goals []control.Goal
	for _, document := range documents {
		goals = append(goals, document.goal)
	}
	return goals
}

func (c *cli) readGoalDocuments(given paths) ([]goalDocument, error) {
	var documents []goalDocument
	err := c.eachFile(given, source.IsGoalDocument, func(name string, content []byte) error {
		written, err := source.DecodeGoal(content)
		if err != nil {
			return err
		}
		goal, err := written.Inlined(func(file string) ([]byte, error) {
			return os.ReadFile(filepath.Join(filepath.Dir(name), filepath.FromSlash(file)))
		})
		if err != nil {
			return err
		}
		documents = append(documents, goalDocument{written, goal})
		return nil
	})
	return documents, err
}

// writeConverted writes what was made. A file that is there and says something else is only
// written over if that was asked for: it may be what somebody has changed by hand.
func (c *cli) writeConverted(directory string, replace, goals bool, written map[string][]byte) error {
	names := make([]string, 0, len(written))
	for name := range written {
		names = append(names, name)
	}
	slices.Sort(names)
	if directory == "" {
		if goals && len(names) > 1 {
			return fmt.Errorf("these are %d goals, and each is a file of its own: --out DIR", len(names))
		}
		_, err := c.stdout.Write(written[names[0]])
		return err
	}
	if err := os.MkdirAll(directory, 0o755); err != nil {
		return err
	}
	for _, name := range names {
		there, err := os.ReadFile(filepath.Join(directory, name))
		switch {
		case errors.Is(err, fs.ErrNotExist), err == nil && (replace || bytes.Equal(there, written[name])):
		case err != nil:
			return err
		default:
			return fmt.Errorf("%s is there already and says something else, so nothing was written (--replace, or --onto to keep both changes)", filepath.Join(directory, name))
		}
	}
	for _, name := range names {
		if err := fsutil.WriteFileAtomic(filepath.Join(directory, name), written[name], 0o644); err != nil {
			return err
		}
		fmt.Fprintln(c.stdout, filepath.Join(directory, name))
	}
	return nil
}

func splitList(value string) []string {
	return strings.FieldsFunc(value, func(char rune) bool { return char == ',' || char == ' ' })
}

package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// logs prints what the copies of an app on this host wrote. It reads the files that the node
// keeps, so it also works while the server is away, and says nothing about other hosts.
func (c *cli) logs(args []string) error {
	flags := c.flagSet("logs")
	goal := flags.String("goal", "", "goal, or workload if that has another `name`")
	lines := flags.Int("lines", 100, "how many of the last lines of each container")
	follow := flags.Bool("follow", false, "go on with what comes, until you stop it")
	directory := flags.String("dir", "/var/log/a4s/allocations", "where the node keeps them")
	if err := parse(flags, args, "goal"); err != nil {
		return err
	}
	if *goal == "" {
		return errors.New("goal is required")
	}
	files, err := logFiles(*directory, *goal)
	if errors.Is(err, fs.ErrPermission) {
		return fmt.Errorf("%w; what apps print belongs to root, so try it with sudo", err)
	}
	if err != nil {
		return err
	}
	if len(files) == 0 {
		return fmt.Errorf("%s has printed nothing on this host", *goal)
	}
	read := make(map[string]int64, len(files))
	for _, name := range files {
		last, end, err := lastLines(name, *lines)
		if err != nil {
			return err
		}
		read[name] = end
		c.printLog(name, last, len(files) > 1)
	}
	if !*follow {
		return nil
	}
	ctx, stop := signalContext()
	defer stop()
	return c.followLogs(ctx, *directory, *goal, read, time.Second)
}

// logFiles are those of the copies of a workload: name-0.log, or name-0.container.log.
func logFiles(directory, workload string) ([]string, error) {
	entries, err := os.ReadDir(directory)
	if err != nil {
		return nil, fmt.Errorf("read logs: %w", err)
	}
	ours := regexp.MustCompile(`^` + regexp.QuoteMeta(workload) + `-[0-9]+(\.[a-z0-9-]+)?\.log$`)
	var files []string
	for _, entry := range entries {
		if entry.Type().IsRegular() && ours.MatchString(entry.Name()) {
			files = append(files, filepath.Join(directory, entry.Name()))
		}
	}
	slices.Sort(files)
	return files, nil
}

// mostOfALog bounds what is read from the end of a file, which can be large.
const mostOfALog = 4 << 20

func lastLines(name string, count int) (last string, end int64, err error) {
	file, err := os.Open(name)
	if err != nil {
		return "", 0, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return "", 0, err
	}
	end = info.Size()
	from := max(0, end-mostOfALog)
	raw, err := io.ReadAll(io.NewSectionReader(file, from, end-from))
	if err != nil {
		return "", 0, err
	}
	all := strings.SplitAfter(string(raw), "\n")
	if from > 0 {
		all = all[1:] // it begins in the middle of a line
	}
	if len(all) > 0 && all[len(all)-1] == "" {
		all = all[:len(all)-1]
	}
	return strings.Join(all[max(0, len(all)-count):], ""), end, nil
}

func (c *cli) followLogs(ctx context.Context, directory, workload string, read map[string]int64, every time.Duration) error {
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(every):
		}
		// A copy that is replaced comes with another file, or begins its own anew.
		files, err := logFiles(directory, workload)
		if err != nil {
			return err
		}
		for _, name := range files {
			more, end, err := readFrom(name, read[name])
			if err != nil {
				return err
			}
			read[name] = end
			c.printLog(name, more, len(files) > 1)
		}
	}
}

func readFrom(name string, from int64) (string, int64, error) {
	file, err := os.Open(name)
	if err != nil {
		return "", from, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return "", from, err
	}
	if info.Size() < from {
		from = 0
	}
	raw, err := io.ReadAll(io.NewSectionReader(file, from, min(info.Size()-from, mostOfALog)))
	return string(raw), from + int64(len(raw)), err
}

// printLog says which container a line is from if there are several.
//
// An app can print whatever it likes, and an agent whatever somebody made it say. Characters that
// a terminal obeys are shown and not obeyed.
func (c *cli) printLog(name, text string, several bool) {
	from := ""
	if several {
		from = strings.TrimSuffix(filepath.Base(name), ".log") + " | "
	}
	scanner := bufio.NewScanner(strings.NewReader(text))
	scanner.Buffer(nil, mostOfALog+1)
	for scanner.Scan() {
		fmt.Fprintln(c.stdout, from+harmless(scanner.Text()))
	}
}

func harmless(line string) string {
	var out strings.Builder
	for _, r := range strings.TrimSuffix(line, "\r") {
		if r != '\t' && (r < ' ' || r >= 0x7f && r < 0xa0) {
			fmt.Fprintf(&out, "\\x%02x", r)
			continue
		}
		out.WriteRune(r)
	}
	return out.String()
}

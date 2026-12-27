package cluster

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Logs answers what kubectl logs asks a kubelet for, and nothing else that one can do.
//
// The Kubernetes API passes the question on, with a certificate that shows that it is the
// API. Whether whoever asks may see logs has been decided there by then.
type Logs struct {
	// Dir is where the node writes the output of its containers.
	Dir        string
	Controller *Controller
	Log        *slog.Logger
}

// Serve listens until the context ends. The files are those of the certificate that it shows,
// and of the authority whose clients it answers.
func (l *Logs) Serve(ctx context.Context, address, certificate, key, clients string) error {
	trusted, err := os.ReadFile(clients)
	if err != nil {
		return err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(trusted) {
		return fmt.Errorf("%s has no certificate in it", clients)
	}
	server := &http.Server{
		Addr: address, Handler: l.handler(), ReadHeaderTimeout: 10 * time.Second,
		TLSConfig: &tls.Config{ClientCAs: pool, ClientAuth: tls.RequireAndVerifyClientCert, MinVersion: tls.VersionTLS13},
		ErrorLog:  slog.NewLogLogger(l.Log.Handler(), slog.LevelDebug),
	}
	go func() {
		<-ctx.Done()
		_ = server.Close()
	}()
	if err := server.ListenAndServeTLS(certificate, key); !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("serve logs: %w", err)
	}
	return nil
}

func (l *Logs) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /containerLogs/{namespace}/{pod}/{container}", l.show)
	refuse := func(what string) http.HandlerFunc {
		return func(answer http.ResponseWriter, _ *http.Request) {
			http.Error(answer, "a4s lets nobody "+what+" a running container", http.StatusForbidden)
		}
	}
	for path, what := range map[string]string{"/exec/": "run commands in", "/run/": "run commands in", "/attach/": "attach to", "/portForward/": "forward ports of"} {
		mux.HandleFunc(path, refuse(what))
	}
	return mux
}

func (l *Logs) show(answer http.ResponseWriter, request *http.Request) {
	// The name of the file comes from the list of what is shown, and never from the question.
	name, known := l.Controller.pods.log(request.PathValue("namespace"), request.PathValue("pod"), request.PathValue("container"))
	if !known {
		http.Error(answer, "a4s has no such container", http.StatusNotFound)
		return
	}
	query := request.URL.Query()
	if query.Get("previous") == "true" {
		http.Error(answer, "a4s has one log for each container, with what it wrote before it was started again", http.StatusBadRequest)
		return
	}
	file, err := os.Open(filepath.Join(l.Dir, filepath.Base(name)))
	if errors.Is(err, os.ErrNotExist) {
		answer.WriteHeader(http.StatusOK) // it has not written anything yet
		return
	}
	if err != nil {
		http.Error(answer, "the log cannot be read", http.StatusInternalServerError)
		l.Log.Warn("cannot read a log", slog.Any("error", err))
		return
	}
	defer file.Close()
	// Somebody else can have had this name before.
	before := l.Controller.Names.foreign(goalOf(name), name)
	if info, err := file.Stat(); err != nil || info.Size() < before {
		before = 0 // it was cut off since, and began anew
	}
	if lines, err := strconv.Atoi(query.Get("tailLines")); err == nil && lines >= 0 {
		if err := seekTail(file, lines); err != nil {
			http.Error(answer, "the log cannot be read", http.StatusInternalServerError)
			return
		}
	}
	if at, err := file.Seek(0, io.SeekCurrent); err == nil && at < before {
		_, _ = file.Seek(before, io.SeekStart)
	}
	var out io.Writer = &flusher{to: answer}
	left := int64(-1)
	if limit, err := strconv.ParseInt(query.Get("limitBytes"), 10, 64); err == nil && limit > 0 {
		left = limit
	}
	answer.Header().Set("Content-Type", "text/plain; charset=utf-8")
	answer.WriteHeader(http.StatusOK)
	follow := query.Get("follow") == "true"
	for {
		var from io.Reader = file
		if left >= 0 {
			from = io.LimitReader(file, left)
		}
		copied, err := io.Copy(out, from)
		if left >= 0 {
			left -= copied
		}
		if err != nil || !follow || left == 0 {
			return
		}
		select {
		case <-request.Context().Done():
			return
		case <-time.After(300 * time.Millisecond):
		}
		if info, err := os.Stat(file.Name()); err != nil {
			return
		} else if at, _ := file.Seek(0, io.SeekCurrent); info.Size() < at {
			// It was cut off to begin anew.
			_, _ = file.Seek(0, io.SeekStart)
		}
	}
}

// goalOf is which goal a log is from: the file is called after the copy and the container.
func goalOf(file string) string {
	allocation, _, _ := strings.Cut(file, ".")
	return allocation[:max(0, strings.LastIndexByte(allocation, '-'))]
}

type flusher struct{ to http.ResponseWriter }

func (f *flusher) Write(content []byte) (int, error) {
	written, err := f.to.Write(content)
	if flush, is := f.to.(http.Flusher); is {
		flush.Flush()
	}
	return written, err
}

// seekTail goes to where the last lines of a file begin, reading it from its end.
func seekTail(file io.ReadSeeker, lines int) error {
	size, err := file.Seek(0, io.SeekEnd)
	if err != nil || lines == 0 {
		return err
	}
	const step = 64 << 10
	block := make([]byte, step)
	found, last := 0, true
	for end := size; end > 0; {
		begin := max(0, end-step)
		part := block[:end-begin]
		if _, err := file.Seek(begin, io.SeekStart); err != nil {
			return err
		}
		if _, err := io.ReadFull(bufio.NewReaderSize(file, len(part)), part); err != nil {
			return err
		}
		for at := len(part); at > 0; {
			at = bytes.LastIndexByte(part[:at], '\n')
			if at < 0 {
				break
			}
			if last && begin+int64(at) == size-1 {
				last = false // the one that ends the last line begins none
				continue
			}
			last = false
			if found++; found == lines {
				_, err := file.Seek(begin+int64(at)+1, io.SeekStart)
				return err
			}
		}
		end = begin
	}
	_, err = file.Seek(0, io.SeekStart)
	return err
}

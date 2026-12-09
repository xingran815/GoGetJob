package source

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os/exec"
	"slices"
	"strings"
	"time"
)

// The Workday client can send its requests through a Python worker that
// uses curl_cffi (issue #35). The request is the same one Go sends: same
// method, URL, headers and body. Only the HTTP library differs.
//
//	requestJSON ──▶ http.Client ──▶ pythonTransport ──▶ python3 -I -c <script>
//	                (redirects,      (one process        stdin: request JSON
//	                 10 s timeout)    per request)       stdout: answer JSON
//
// Everything else (pausing, status checks, Retry-After, body limit,
// pagination) stays in Go.

//go:embed workday_worker.py
var workdayWorkerScript string

// defaultWorkerTimeout is the worker's timeout for a request whose
// context has no deadline. http.Client.Timeout gives one, so it is rare.
const defaultWorkerTimeout = 10 * time.Second

// workerStderrLimit is how much of the worker's stderr goes into an error.
const workerStderrLimit = 500

// workerKillWait is how long Go waits for the worker's pipes to close
// after the process was killed (a child process may still hold them).
const workerKillWait = 2 * time.Second

// NewWorkdayPythonClient returns an http.Client for NewWorkday that sends
// each request through workday_worker.py, run by the Python at python
// (a path, or a name looked up in PATH), which must have curl_cffi.
// Like NewWorkday's default client, one request has 10 seconds.
// maxBodyBytes <= 0 means DefaultMaxBodyBytes: the worker reads at most
// one byte more than that, so Go still sees an answer that is too big.
func NewWorkdayPythonClient(python string, maxBodyBytes int64) *http.Client {
	return &http.Client{
		Timeout:   10 * time.Second,
		Transport: newPythonTransport(python, maxBodyBytes),
	}
}

// checkPythonTimeout bounds CheckWorkdayPython: a hanging Python must not
// hang the cron poll (poll.sh's lock would then skip every later run).
const checkPythonTimeout = 30 * time.Second

// CheckWorkdayPython checks that python runs and has curl_cffi, so a
// wrong workday.python stops the poll before it sends a request.
func CheckWorkdayPython(ctx context.Context, python string) error {
	ctx, cancel := context.WithTimeout(ctx, checkPythonTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, python, "-I", "-c", "import curl_cffi")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("workday python %s (needs curl_cffi): %v: %s", python, err, lastLine(stderr.String()))
	}
	return nil
}

// pythonTransport is an http.RoundTripper that starts the Python worker
// once per request. It sends the request once: no retry, no redirect.
type pythonTransport struct {
	python       string
	maxBodyBytes int64
}

var _ http.RoundTripper = (*pythonTransport)(nil)

func newPythonTransport(python string, maxBodyBytes int64) *pythonTransport {
	if maxBodyBytes <= 0 {
		maxBodyBytes = DefaultMaxBodyBytes
	}
	return &pythonTransport{python: python, maxBodyBytes: maxBodyBytes}
}

// workerRequest is what the worker reads on stdin.
type workerRequest struct {
	Method       string      `json:"method"`
	URL          string      `json:"url"`
	Headers      [][2]string `json:"headers"`
	Body         *string     `json:"body"`    // base64; nil = no body
	Timeout      float64     `json:"timeout"` // seconds
	MaxBodyBytes int64       `json:"max_body_bytes"`
}

// workerAnswer is what the worker writes on stdout.
type workerAnswer struct {
	Status  int         `json:"status"`
	Headers [][2]string `json:"headers"`
	Body    string      `json:"body"` // base64, already decoded from gzip
}

// RoundTrip sends req through the worker. Any failure (Python missing,
// a crash, an exit code other than 0, output that is not the expected
// JSON, a cancelled context) is an error, never a half answer.
func (transport *pythonTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	input, err := transport.workerInput(req)
	if err != nil {
		return nil, err
	}

	ctx := req.Context()
	cmd := exec.CommandContext(ctx, transport.python, "-I", "-c", workdayWorkerScript)
	cmd.WaitDelay = workerKillWait
	cmd.Stdin = bytes.NewReader(input)
	// base64 makes the body 4/3 as long; 1 MB more for status and headers.
	stdout := &cappedBuffer{limit: (transport.maxBodyBytes+1)*4/3 + 4 + 1<<20}
	stderr := &cappedBuffer{limit: workerStderrLimit}
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	if err := cmd.Run(); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, fmt.Errorf("workday worker: %w", ctxErr) // killed: cancel or timeout
		}
		return nil, fmt.Errorf("workday worker: %v: %s", err, lastLine(stderr.String()))
	}
	if stdout.overflow {
		return nil, fmt.Errorf("workday worker: answer over %d bytes", stdout.limit)
	}
	return transport.response(req, stdout.Bytes())
}

// workerInput builds the worker's stdin from req, with the headers Go's
// own transport would add, so the server sees the same request.
func (transport *pythonTransport) workerInput(req *http.Request) ([]byte, error) {
	var body *string
	if req.Body != nil && req.Body != http.NoBody {
		data, err := io.ReadAll(req.Body)
		req.Body.Close() // a RoundTripper must close the body, even on error
		if err != nil {
			return nil, fmt.Errorf("workday worker: read request body: %w", err)
		}
		encoded := base64.StdEncoding.EncodeToString(data)
		body = &encoded
	}

	headers := make([][2]string, 0, len(req.Header)+1)
	for _, name := range slices.Sorted(maps.Keys(req.Header)) { // sorted, as Go's transport sends them
		for _, value := range req.Header[name] {
			headers = append(headers, [2]string{name, value})
		}
	}
	if req.Header.Get("Accept-Encoding") == "" {
		headers = append(headers, [2]string{"Accept-Encoding", "gzip"}) // as Go's transport does
	}

	timeout := defaultWorkerTimeout
	if deadline, ok := req.Context().Deadline(); ok {
		timeout = time.Until(deadline)
	}
	if timeout <= 0 {
		return nil, fmt.Errorf("workday worker: %w", context.DeadlineExceeded)
	}

	input, err := json.Marshal(workerRequest{
		Method:       req.Method,
		URL:          req.URL.String(),
		Headers:      headers,
		Body:         body,
		Timeout:      timeout.Seconds(),
		MaxBodyBytes: transport.maxBodyBytes,
	})
	if err != nil {
		return nil, fmt.Errorf("workday worker: encode request: %w", err)
	}
	return input, nil
}

// response turns the worker's stdout into an *http.Response for req.
func (transport *pythonTransport) response(req *http.Request, stdout []byte) (*http.Response, error) {
	var answer workerAnswer
	dec := json.NewDecoder(bytes.NewReader(stdout))
	dec.DisallowUnknownFields()
	err := dec.Decode(&answer)
	if err == nil && dec.More() {
		err = errors.New("text after the JSON value")
	}
	if err != nil {
		return nil, fmt.Errorf("workday worker: output is not the expected JSON: %v: %q", err, firstBytes(string(stdout), 200))
	}
	if answer.Status < 100 || answer.Status > 999 {
		return nil, fmt.Errorf("workday worker: bad status %d", answer.Status)
	}
	body, err := base64.StdEncoding.DecodeString(answer.Body)
	if err != nil {
		return nil, fmt.Errorf("workday worker: body is not base64: %w", err)
	}

	header := make(http.Header, len(answer.Headers))
	for _, pair := range answer.Headers {
		header.Add(pair[0], pair[1])
	}
	return &http.Response{
		Status:        fmt.Sprintf("%d %s", answer.Status, http.StatusText(answer.Status)),
		StatusCode:    answer.Status,
		Proto:         "HTTP/1.1",
		ProtoMajor:    1,
		ProtoMinor:    1,
		Header:        header,
		Body:          io.NopCloser(bytes.NewReader(body)),
		ContentLength: int64(len(body)),
		Request:       req,
	}, nil
}

// cappedBuffer keeps the first limit bytes written to it and notes that
// more came. It never fails a write, so the process is not stopped by a
// broken pipe before Go can read its exit code.
type cappedBuffer struct {
	bytes.Buffer
	limit    int64
	overflow bool
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	room := b.limit - int64(b.Len())
	if int64(len(p)) > room {
		b.overflow = true
		if room > 0 {
			b.Buffer.Write(p[:room])
		}
		return len(p), nil
	}
	return b.Buffer.Write(p)
}

// lastLine returns the last non-empty line of text, cut to
// workerStderrLimit bytes: of a Python traceback, the line with the error.
func lastLine(text string) string {
	if strings.TrimSpace(text) == "" {
		return "(no stderr)"
	}
	lines := strings.Split(strings.TrimSpace(text), "\n")
	return firstBytes(strings.TrimSpace(lines[len(lines)-1]), workerStderrLimit)
}

// firstBytes returns text cut to at most limit bytes.
func firstBytes(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	return text[:limit] + "..."
}

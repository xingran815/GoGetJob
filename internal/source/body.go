package source

import (
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
)

// DefaultMaxBodyBytes caps how much of an ATS response is read, so a broken
// or hostile server can't fill the VM's memory. The biggest board today
// (Greenhouse nebius, with content=true) is about 6 MB.
const DefaultMaxBodyBytes int64 = 20 << 20 // 20 MiB

// userAgent names this tool in every ATS request, instead of Go's default
// "Go-http-client/1.1", which some APIs throttle sooner. No personal data.
const userAgent = "gogetjob/1.0 (personal job search tool)"

// decodeBody decodes the JSON in r into v. A body larger than maxBodyBytes
// is an error of its own, not a JSON error from a cut-off read.
func decodeBody(r io.Reader, v any, maxBodyBytes int64) error {
	// Read one byte past the limit: getting it means the body is too big.
	data, err := io.ReadAll(io.LimitReader(r, maxBodyBytes+1))
	if err != nil {
		return fmt.Errorf("read body: %w", err)
	}
	if int64(len(data)) > maxBodyBytes {
		return fmt.Errorf("response larger than %d bytes", maxBodyBytes)
	}
	if err := json.Unmarshal(data, v); err != nil {
		return fmt.Errorf("decode json: %w", err)
	}
	return nil
}

// decodeXMLBody decodes the XML in r into v, with the same size limit and
// error wording as decodeBody.
func decodeXMLBody(r io.Reader, v any, maxBodyBytes int64) error {
	data, err := io.ReadAll(io.LimitReader(r, maxBodyBytes+1))
	if err != nil {
		return fmt.Errorf("read body: %w", err)
	}
	if int64(len(data)) > maxBodyBytes {
		return fmt.Errorf("response larger than %d bytes", maxBodyBytes)
	}
	if err := xml.Unmarshal(data, v); err != nil {
		return fmt.Errorf("decode xml: %w", err)
	}
	return nil
}

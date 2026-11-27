package source

import (
	"encoding/json"
	"fmt"
	"io"
)

// maxBodyBytes caps how much of an ATS response is read, so a broken or
// hostile server can't fill the VM's memory. The biggest board today
// (Greenhouse nebius, with content=true) is about 6 MB.
//
// A var, not a const, only so tests can lower it.
var maxBodyBytes int64 = 20 << 20 // 20 MiB

// decodeBody decodes the JSON in r into v. A body larger than maxBodyBytes
// is an error of its own, not a JSON error from a cut-off read.
func decodeBody(r io.Reader, v any) error {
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

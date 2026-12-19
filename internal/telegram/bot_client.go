package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
)

// botClient sends requests to the Bot API as one bot. The sender and the
// tap receiver share it.
type botClient struct {
	httpClient *http.Client
	baseURL    string // apiBaseURL; a test server in tests
	token      string // the bot token: part of every request URL, so never in an error or a log line
}

// post sends body as JSON to one method of the Bot API, e.g. "sendMessage".
// An error means that no answer came. It never holds the token.
func (c botClient) post(ctx context.Context, method string, body any) (*http.Response, error) {
	data, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("encode request: %w", err)
	}
	requestURL := c.baseURL + "/bot" + c.token + "/" + method
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, requestURL, bytes.NewReader(data))
	if err != nil {
		// A bad character in the token: url.Parse's error holds the URL.
		return nil, fmt.Errorf("build request, check %s: %w", TokenEnv, withoutURL(err))
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		// No answer: the network, DNS or Telegram is down, or the timeout.
		return nil, fmt.Errorf("send: %w", withoutURL(err))
	}
	return resp, nil
}

package calmail

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"
)

// Client hands messages to the administration interface of a calendar
// server.
type Client struct {
	url, token string
	client     *http.Client
}

// NewClient returns a client for the address that takes messages. ca is
// a file with the authorities of its certificate ("": the system's).
func NewClient(url, token, ca string, timeout time.Duration) (*Client, error) {
	tc, err := ClientTLS(ca)
	if err != nil {
		return nil, fmt.Errorf("calendar.ca: %w", err)
	}

	return &Client{url: url, token: token, client: &http.Client{
		Timeout:   timeout,
		Transport: &http.Transport{TLSClientConfig: tc, ForceAttemptHTTP2: true, IdleConnTimeout: 90 * time.Second},
		// A redirect could carry the token and the message elsewhere.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}, nil
}

// ClientTLS is the TLS configuration of a client that trusts the
// authorities in the file ca, or the system's when it is "".
func ClientTLS(ca string) (*tls.Config, error) {
	tc := &tls.Config{MinVersion: tls.VersionTLS12}
	if ca == "" {
		return tc, nil
	}

	pem, err := os.ReadFile(ca)
	if err != nil {
		return nil, err
	}

	tc.RootCAs = x509.NewCertPool()
	if !tc.RootCAs.AppendCertsFromPEM(pem) {
		return nil, errors.New("no certificate in the file")
	}

	return tc, nil
}

// RefusedError is an answer that another attempt does not change.
type RefusedError struct{ Status int }

func (e *RefusedError) Error() string {
	return fmt.Sprintf("the calendar server refused the message with status %d", e.Status)
}

// Outcome is what became of a message at the calendar server.
type Outcome struct {
	Result string `json:"result"`
	Reason string `json:"reason"`
}

// maxAnswer bounds the answer that is read.
const maxAnswer = 64 << 10

// Deliver hands in one message. Any error but a RefusedError is worth
// another attempt: a refused token or a wrong path is a mistake of the
// configuration, which somebody corrects.
func (c *Client) Deliver(ctx context.Context, m *Message) (Outcome, error) {
	var out Outcome

	sent := *m
	sent.Received = time.Time{}

	body, err := json.Marshal(&sent)
	if err != nil {
		return out, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url, bytes.NewReader(body))
	if err != nil {
		return out, err
	}

	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "shardpost")

	resp, err := c.client.Do(req)
	if err != nil {
		return out, err
	}
	defer func() { _ = resp.Body.Close() }()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswer))

	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusUnprocessableEntity:
		return out, &RefusedError{Status: resp.StatusCode}
	default:
		return out, fmt.Errorf("the calendar server answered with status %d", resp.StatusCode)
	}

	if err != nil {
		return out, err
	}

	if err := json.Unmarshal(raw, &out); err != nil || out.Result == "" {
		return out, errors.New("the answer of the calendar server is not understood")
	}

	return out, nil
}

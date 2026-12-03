package cloudstack

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/sirupsen/logrus"
)

// Feed is a source of registry change events. Watch opens a stream starting
// after revision since; since == 0 asks for a full snapshot first. The
// returned channel is closed when the stream ends (disconnect, error or ctx
// cancellation). A non-nil error means the stream could not be opened.
type Feed interface {
	Watch(ctx context.Context, since int64) (<-chan Event, error)
}

// HTTPFeed implements Feed against cloud-stack's GET /v1/registry/watch,
// a streamed NDJSON response authenticated with a bearer token.
type HTTPFeed struct {
	baseURL string
	token   string
	client  *http.Client
	logger  *logrus.Logger
}

// NewHTTPFeed creates an HTTP feed. handshakeTimeout bounds connecting and
// receiving response headers; the stream itself has no overall deadline.
func NewHTTPFeed(baseURL, token string, handshakeTimeout time.Duration, logger *logrus.Logger) *HTTPFeed {
	if logger == nil {
		logger = logrus.New()
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	if handshakeTimeout > 0 {
		tr.ResponseHeaderTimeout = handshakeTimeout
	}
	return &HTTPFeed{
		baseURL: strings.TrimRight(baseURL, "/"),
		token:   token,
		client:  &http.Client{Transport: tr},
		logger:  logger,
	}
}

// Watch implements Feed.
func (f *HTTPFeed) Watch(ctx context.Context, since int64) (<-chan Event, error) {
	u := f.baseURL + "/v1/registry/watch?revision=" + url.QueryEscape(strconv.FormatInt(since, 10))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, fmt.Errorf("cloudstack: building watch request: %w", err)
	}
	req.Header.Set("Accept", "application/x-ndjson")
	if f.token != "" {
		req.Header.Set("Authorization", "Bearer "+f.token)
	}

	resp, err := f.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("cloudstack: connecting to registry feed: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
		return nil, fmt.Errorf("cloudstack: registry feed returned %s", resp.Status)
	}

	out := make(chan Event)
	go func() {
		defer close(out)
		defer resp.Body.Close()
		sc := bufio.NewScanner(resp.Body)
		sc.Buffer(make([]byte, 64*1024), 16*1024*1024)
		for sc.Scan() {
			line := strings.TrimSpace(sc.Text())
			if line == "" {
				continue
			}
			ev, err := decodeEvent([]byte(line))
			if err != nil {
				f.logger.Warnf("cloudstack: skipping malformed feed line: %v", err)
				continue
			}
			select {
			case out <- ev:
			case <-ctx.Done():
				return
			}
		}
		if err := sc.Err(); err != nil && ctx.Err() == nil {
			f.logger.Warnf("cloudstack: registry feed stream error: %v", err)
		}
	}()
	return out, nil
}

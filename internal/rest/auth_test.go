package rest

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/geekychris/godns/internal/config"
	"github.com/geekychris/godns/internal/metrics"
	"github.com/geekychris/godns/plugins/memory"
)

func newAuthTestServer(t *testing.T, token string, logger *logrus.Logger) *RESTServer {
	t.Helper()
	p, err := memory.NewMemoryPlugin(map[string]interface{}{})
	require.NoError(t, err)
	cfg := &config.Config{REST: config.RESTConfig{Enabled: true, Address: "127.0.0.1", AuthToken: token}}
	srv := NewServer(cfg, logger, p.(*memory.MemoryPlugin), metrics.New())
	return srv.(*RESTServer)
}

func doReq(s *RESTServer, method, path, auth, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	rec := httptest.NewRecorder()
	s.router.ServeHTTP(rec, req)
	return rec
}

const putBody = `{"hostname":"a.example.com","ips":["10.0.0.1"]}`

func TestWritesRequireToken(t *testing.T) {
	s := newAuthTestServer(t, "s3cret", logrus.New())

	rec := doReq(s, http.MethodPut, "/api/entries", "", putBody)
	assert.Equal(t, http.StatusUnauthorized, rec.Code)
	assert.Contains(t, rec.Header().Get("WWW-Authenticate"), "Bearer")

	assert.Equal(t, http.StatusUnauthorized, doReq(s, http.MethodPut, "/api/entries", "Bearer wrong", putBody).Code)
	assert.Equal(t, http.StatusUnauthorized, doReq(s, http.MethodPut, "/api/entries", "Basic s3cret", putBody).Code)
	assert.Equal(t, http.StatusUnauthorized, doReq(s, http.MethodDelete, "/api/entries/a.example.com", "", "").Code)

	// Nothing was written by the rejected requests.
	assert.Equal(t, http.StatusNotFound, doReq(s, http.MethodGet, "/api/entries/a.example.com", "", "").Code)

	ok := doReq(s, http.MethodPut, "/api/entries", "Bearer s3cret", putBody)
	assert.Less(t, ok.Code, 300, ok.Body.String())
	assert.Equal(t, http.StatusOK, doReq(s, http.MethodGet, "/api/entries/a.example.com", "", "").Code)
	assert.Less(t, doReq(s, http.MethodDelete, "/api/entries/a.example.com", "bearer s3cret", "").Code, 300)

	// Reads, health and metrics stay open.
	assert.Equal(t, http.StatusOK, doReq(s, http.MethodGet, "/api/entries", "", "").Code)
	assert.Equal(t, http.StatusOK, doReq(s, http.MethodGet, "/api/health", "", "").Code)
	assert.Equal(t, http.StatusOK, doReq(s, http.MethodGet, "/metrics", "", "").Code)
}

func TestWritesRefusedWithoutConfiguredToken(t *testing.T) {
	s := newAuthTestServer(t, "", logrus.New())
	assert.Equal(t, http.StatusForbidden, doReq(s, http.MethodPut, "/api/entries", "", putBody).Code)
	// An empty bearer must not match an empty configured token.
	assert.Equal(t, http.StatusForbidden, doReq(s, http.MethodPut, "/api/entries", "Bearer ", putBody).Code)
	assert.Equal(t, http.StatusForbidden, doReq(s, http.MethodDelete, "/api/entries/x", "Bearer anything", "").Code)
	assert.Equal(t, http.StatusOK, doReq(s, http.MethodGet, "/api/health", "", "").Code)
}

func TestTokenNotLogged(t *testing.T) {
	var buf bytes.Buffer
	logger := logrus.New()
	logger.SetOutput(&buf)
	logger.SetLevel(logrus.DebugLevel)

	s := newAuthTestServer(t, "s3cret-token-value", logger)
	doReq(s, http.MethodPut, "/api/entries", "Bearer s3cret-token-value", putBody)
	doReq(s, http.MethodPut, "/api/entries", "Bearer guess-token-value", putBody)

	assert.NotContains(t, buf.String(), "s3cret-token-value")
	assert.NotContains(t, buf.String(), "guess-token-value")
	assert.NotEmpty(t, buf.String())
}

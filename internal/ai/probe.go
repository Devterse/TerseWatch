package ai

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/anthropics/anthropic-sdk-go"

	"github.com/Devterse/TerseWatch/internal/config"
)

// AuthFailure reports whether err is a permanent key/model problem from the
// Claude API (401, 403 or 404) and returns its status and an operator hint.
// Such errors fail every analysis until the config or key is fixed, so
// callers log them at Error; other failures (429, 5xx, timeouts) are transient.
func AuthFailure(err error) (status int, hint string, ok bool) {
	var apiErr *anthropic.Error
	if !errors.As(err, &apiErr) {
		return 0, "", false
	}
	switch apiErr.StatusCode {
	case http.StatusUnauthorized:
		return apiErr.StatusCode, "the API key was rejected: check the environment variable named by ai.api_key_env", true
	case http.StatusForbidden:
		return apiErr.StatusCode, "the API key may not use this model or workspace: check the key's permissions and ai.model", true
	case http.StatusNotFound:
		return apiErr.StatusCode, "unknown model: check ai.model (e.g. " + config.DefaultAIConfig().Model + ")", true
	}
	return 0, "", false
}

// Probe checks once that apiKey is accepted and cfg.Model exists for it, by
// reading the model's metadata (GET /v1/models/{model}; no tokens are billed
// and no incident data is sent). ctx bounds the call. Use AuthFailure on the
// error to tell a bad key or model from a transient failure. Only
// WithBaseURL, WithHTTPClient and WithMaxRetries apply.
func Probe(ctx context.Context, cfg config.AIConfig, apiKey string, opts ...Option) error {
	o := options{maxRetries: defaultMaxRetries}
	for _, f := range opts {
		f(&o)
	}
	if strings.TrimSpace(apiKey) == "" {
		return errors.New("ai: probe: no API key")
	}
	model := withDefaults(cfg).Model
	c := newSDKClient(apiKey, o.baseURL, o.httpClient, o.maxRetries)
	if _, err := c.c.Models.Get(ctx, model, anthropic.ModelGetParams{}); err != nil {
		return fmt.Errorf("ai: probe model %q: %w", model, err)
	}
	return nil
}

package openrouter

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"strings"

	"github.com/trobrock/notch/internal/model"
)

const defaultGoURL = "https://opencode.ai/inference/go"

type OpenCodeGoConfig struct {
	APIKey     string
	BaseURL    string
	UserAgent  string
	HTTPClient *http.Client
}

func NewOpenCodeGo(cfg OpenCodeGoConfig) model.DiscoverableProvider {
	baseURL := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if baseURL == "" {
		baseURL = defaultGoURL
	}
	client := cfg.HTTPClient
	if client == nil {
		client = http.DefaultClient
	}
	userAgent := cfg.UserAgent
	if userAgent == "" {
		userAgent = "notch/dev"
	}
	noRedirects := *client
	noRedirects.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &provider{apiKey: cfg.APIKey, baseURL: baseURL + "/openai/v1",
		httpClient: &noRedirects, goCatalogURL: baseURL + "/v1/models", userAgent: userAgent}
}

func secureGoEndpoint(endpoint string) bool {
	u, err := url.Parse(endpoint)
	if err != nil || u.Hostname() == "" || u.User != nil {
		return false
	}
	if u.Scheme == "https" {
		return true
	}
	ip, _ := netip.ParseAddr(u.Hostname())
	return u.Scheme == "http" && ip.IsLoopback()
}

func (p *provider) name() string {
	if p.goCatalogURL != "" {
		return "opencode-go"
	}
	return "openrouter"
}

func goReasoningSignature(modelID string) string { return "opencode-go:" + modelID }

func (p *provider) listGoModels(ctx context.Context) ([]model.ModelInfo, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.goCatalogURL, nil)
	if err != nil {
		return nil, fmt.Errorf("opencode-go: create model-list request: %w", err)
	}
	req.Header.Set("User-Agent", p.userAgent)
	resp, err := p.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("opencode-go: list models: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, httpStatusError(p.name(), resp)
	}
	var envelope struct {
		Data []struct {
			ID    string
			Name  string
			Type  string
			Limit struct {
				Context int
			}
			Capabilities struct {
				Reasoning struct {
					Supported bool
				}
			}
		}
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 32<<20)).Decode(&envelope); err != nil {
		return nil, fmt.Errorf("opencode-go: decode model list: %w", err)
	}
	models := make([]model.ModelInfo, 0, len(envelope.Data))
	for _, item := range envelope.Data {
		if item.Type == "chat" && item.ID != "" {
			models = append(models, model.ModelInfo{ID: item.ID, Name: item.Name,
				ContextWindow: item.Limit.Context, Reasoning: item.Capabilities.Reasoning.Supported})
		}
	}
	return models, nil
}

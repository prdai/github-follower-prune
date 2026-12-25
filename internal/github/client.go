package github

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/prdai/github-follower-prune/internal/types"
)

const (
	githubAPIVersion    = "2026-03-10"
	defaultRESTBaseURL  = "https://api.github.com"
	defaultGraphQLURL   = "https://api.github.com/graphql"
	defaultHTTPTimeout  = 30 * time.Second
	maxErrorBodyBytes   = 512
	maxDrainBodyBytes   = 4096
	defaultMutationWait = time.Second
)

type githubClient struct {
	client        *http.Client
	sharedHeaders map[string]string
	userName      string
	restBaseURL   string
	graphqlURL    string
	mutationDelay time.Duration
	sleep         func(context.Context, time.Duration) error
	now           func() time.Time
}

func NewGithubClient(config *types.Config) (*githubClient, error) {
	token := os.Getenv("GH_TOKEN")
	if token == "" {
		return nil, fmt.Errorf("GH_TOKEN is not set: add it to .env or export it")
	}
	return &githubClient{
		client: &http.Client{Timeout: defaultHTTPTimeout},
		sharedHeaders: map[string]string{
			"Accept":               "application/vnd.github+json",
			"X-GitHub-Api-Version": githubAPIVersion,
			"Authorization":        fmt.Sprintf("Bearer %s", token),
		},
		userName:      config.UserName,
		restBaseURL:   defaultRESTBaseURL,
		graphqlURL:    defaultGraphQLURL,
		mutationDelay: defaultMutationWait,
		sleep:         sleepWithContext,
		now:           time.Now,
	}, nil
}

func (g *githubClient) applySharedHeaders(request *http.Request) {
	for headerName, headerValue := range g.sharedHeaders {
		request.Header.Set(headerName, headerValue)
	}
}

func (g *githubClient) newRequest(ctx context.Context, method string, uri string, body []byte) (*http.Request, error) {
	var bodyReader io.Reader
	if body != nil {
		bodyReader = bytes.NewReader(body)
	}
	request, err := http.NewRequestWithContext(ctx, method, uri, bodyReader)
	if err != nil {
		return nil, fmt.Errorf("building %s %s request: %w", method, uri, err)
	}
	g.applySharedHeaders(request)
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	return request, nil
}

func (g *githubClient) do(ctx context.Context, method string, uri string, body []byte, responseBody any) error {
	return g.doWithRetry(ctx, method, uri, body, func(response *http.Response) (bool, error) {
		if responseBody == nil {
			return false, nil
		}
		if err := json.NewDecoder(response.Body).Decode(responseBody); err != nil {
			return false, fmt.Errorf("decoding %s %s response: %w", method, uri, err)
		}
		return false, nil
	})
}

type graphQLRequest struct {
	Query     string         `json:"query"`
	Variables map[string]any `json:"variables,omitempty"`
}

type graphQLError struct {
	Type    string `json:"type"`
	Message string `json:"message"`
}

type graphQLResponse struct {
	Data   json.RawMessage `json:"data"`
	Errors []graphQLError  `json:"errors"`
}

func (g *githubClient) doGraphQL(ctx context.Context, query string, variables map[string]any, data any) error {
	payload, err := json.Marshal(graphQLRequest{
		Query:     query,
		Variables: variables,
	})
	if err != nil {
		return fmt.Errorf("encoding graphql request: %w", err)
	}
	return g.doWithRetry(ctx, http.MethodPost, g.graphqlURL, payload, func(response *http.Response) (bool, error) {
		var envelope graphQLResponse
		if err := json.NewDecoder(response.Body).Decode(&envelope); err != nil {
			return false, fmt.Errorf("decoding graphql response: %w", err)
		}
		if len(envelope.Errors) > 0 {
			return isGraphQLRateLimit(envelope.Errors), formatGraphQLErrors(envelope.Errors)
		}
		if data == nil {
			return false, nil
		}
		if err := json.Unmarshal(envelope.Data, data); err != nil {
			return false, fmt.Errorf("decoding graphql data: %w", err)
		}
		return false, nil
	})
}

func (g *githubClient) doWithRetry(
	ctx context.Context,
	method string,
	uri string,
	body []byte,
	parse func(*http.Response) (bool, error),
) error {
	var lastErr error
	for attempt := range maxRetryAttempts {
		request, err := g.newRequest(ctx, method, uri, body)
		if err != nil {
			return err
		}
		response, err := g.client.Do(request)
		if err != nil {
			if ctx.Err() != nil {
				return fmt.Errorf("%s %s: %w", method, uri, err)
			}
			lastErr = fmt.Errorf("%s %s: %w", method, uri, err)
			if err := g.waitRetry(ctx, nil, attempt, lastErr); err != nil {
				return err
			}
			continue
		}
		retryable, headers, err := handleAttemptResponse(method, uri, response, parse)
		if err == nil {
			return nil
		}
		lastErr = err
		if !retryable {
			return err
		}
		if err := g.waitRetry(ctx, headers, attempt, lastErr); err != nil {
			return err
		}
	}
	return lastErr
}

func handleAttemptResponse(
	method string,
	uri string,
	response *http.Response,
	parse func(*http.Response) (bool, error),
) (bool, http.Header, error) {
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, maxDrainBodyBytes))
		_ = response.Body.Close()
	}()
	if response.StatusCode < 200 || response.StatusCode > 299 {
		errBody, _ := io.ReadAll(io.LimitReader(response.Body, maxErrorBodyBytes))
		err := fmt.Errorf("%s %s: unexpected status %d: %s", method, uri, response.StatusCode, strings.TrimSpace(string(errBody)))
		return isRetryableStatus(response.StatusCode, response.Header, errBody), response.Header, err
	}
	retryable, err := parse(response)
	return retryable, response.Header, err
}

func (g *githubClient) waitRetry(ctx context.Context, headers http.Header, attempt int, lastErr error) error {
	if attempt >= maxRetryAttempts-1 {
		return lastErr
	}
	delay, ok := retryDelay(headers, attempt, g.now())
	if !ok {
		return fmt.Errorf("rate limit wait exceeds %s: %w", maxRetryWait, lastErr)
	}
	if err := g.sleep(ctx, delay); err != nil {
		return fmt.Errorf("waiting to retry: %w", err)
	}
	return nil
}

func isGraphQLRateLimit(errs []graphQLError) bool {
	for _, err := range errs {
		if err.Type == "RATE_LIMITED" || strings.Contains(strings.ToLower(err.Message), "rate limit") {
			return true
		}
	}
	return false
}

func formatGraphQLErrors(errs []graphQLError) error {
	messages := make([]string, 0, len(errs))
	for _, err := range errs {
		messages = append(messages, err.Message)
	}
	return fmt.Errorf("graphql error: %s", strings.Join(messages, "; "))
}

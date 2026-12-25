package github

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func newTestClient(server *httptest.Server, sleepFn func(context.Context, time.Duration) error) *githubClient {
	if sleepFn == nil {
		sleepFn = func(context.Context, time.Duration) error { return nil }
	}
	return &githubClient{
		client: server.Client(),
		sharedHeaders: map[string]string{
			"Accept":               "application/vnd.github+json",
			"X-GitHub-Api-Version": githubAPIVersion,
			"Authorization":        "Bearer test-token",
		},
		userName:      "target",
		restBaseURL:   server.URL,
		graphqlURL:    server.URL + "/graphql",
		mutationDelay: defaultMutationWait,
		sleep:         sleepFn,
		now:           time.Now,
	}
}

func TestGetFollowersPage(t *testing.T) {
	var gotVars map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/graphql" || r.Method != http.MethodPost {
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
		var req graphQLRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		gotVars = req.Variables
		_, _ = w.Write([]byte(`{
			"data": {
				"user": {
					"followers": {
						"pageInfo": {"hasNextPage": true, "endCursor": "cursor-1"},
						"nodes": [
							{"login": "alice", "followers": {"totalCount": 1200}, "following": {"totalCount": 2500}},
							null,
							{"login": "bob", "followers": {"totalCount": 10}, "following": {"totalCount": 5}}
						]
					}
				}
			}
		}`))
	}))
	defer server.Close()

	client := newTestClient(server, nil)
	page, err := client.getFollowersPage(context.Background(), "target", "cursor-0")
	if err != nil {
		t.Fatalf("getFollowersPage failed: %v", err)
	}
	if gotVars["login"] != "target" || gotVars["after"] != "cursor-0" {
		t.Fatalf("unexpected variables: %#v", gotVars)
	}
	if !page.HasNextPage || page.EndCursor != "cursor-1" {
		t.Fatalf("unexpected pageInfo: %+v", page)
	}
	if len(page.Users) != 2 {
		t.Fatalf("len(Users) = %d, want 2 (null skipped)", len(page.Users))
	}
	if page.Users[0] != (GithubUser{Login: "alice", Followers: 1200, Following: 2500}) {
		t.Fatalf("Users[0] = %+v", page.Users[0])
	}
	if page.Users[1] != (GithubUser{Login: "bob", Followers: 10, Following: 5}) {
		t.Fatalf("Users[1] = %+v", page.Users[1])
	}
}

func TestGetFollowersPageErrors(t *testing.T) {
	t.Run("retries graphql RATE_LIMITED error and succeeds", func(t *testing.T) {
		var attempts atomic.Int32
		var slept []time.Duration
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if attempts.Add(1) == 1 {
				w.Header().Set("Retry-After", "3")
				_, _ = w.Write([]byte(`{"errors":[{"type":"RATE_LIMITED","message":"API rate limit already exceeded"}]}`))
				return
			}
			_, _ = w.Write([]byte(`{"data":{"user":{"followers":{"pageInfo":{"hasNextPage":false,"endCursor":""},"nodes":[]}}}}`))
		}))
		defer server.Close()

		client := newTestClient(server, func(_ context.Context, d time.Duration) error {
			slept = append(slept, d)
			return nil
		})
		page, err := client.getFollowersPage(context.Background(), "target", "")
		if err != nil {
			t.Fatalf("expected retry to succeed, got: %v", err)
		}
		if len(page.Users) != 0 || page.HasNextPage {
			t.Fatalf("unexpected page: %+v", page)
		}
		if attempts.Load() != 2 {
			t.Fatalf("attempts = %d, want 2", attempts.Load())
		}
		if len(slept) != 1 || slept[0] != 3*time.Second {
			t.Fatalf("slept = %v, want [3s]", slept)
		}
	})

	t.Run("fails fast on non-rate-limit graphql error", func(t *testing.T) {
		var attempts atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			attempts.Add(1)
			_, _ = w.Write([]byte(`{"errors":[{"type":"NOT_FOUND","message":"Could not resolve to a User"}]}`))
		}))
		defer server.Close()

		client := newTestClient(server, nil)
		_, err := client.getFollowersPage(context.Background(), "ghost", "")
		if err == nil || !strings.Contains(err.Error(), "Could not resolve") {
			t.Fatalf("unexpected error: %v", err)
		}
		if attempts.Load() != 1 {
			t.Fatalf("attempts = %d, want 1", attempts.Load())
		}
	})

	t.Run("returns error when user is null", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"data":{"user":null}}`))
		}))
		defer server.Close()

		client := newTestClient(server, nil)
		_, err := client.getFollowersPage(context.Background(), "missing", "")
		if err == nil || !strings.Contains(err.Error(), "not found") {
			t.Fatalf("unexpected error: %v", err)
		}
	})
}

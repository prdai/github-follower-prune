package github

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prdai/github-follower-prune/internal/types"
)

func TestPruneMassFollowersPipelineAndPacing(t *testing.T) {
	firstBlockStarted := make(chan struct{})
	var (
		mu             sync.Mutex
		blockOps       []string
		slept          []time.Duration
		inFlightWrites atomic.Int32
		maxWrites      atomic.Int32
		graphqlPages   atomic.Int32
	)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/graphql" {
			var req graphQLRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Errorf("decode graphql request: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			pageNum := graphqlPages.Add(1)
			if pageNum == 1 {
				_, _ = w.Write([]byte(`{
					"data": {
						"user": {
							"followers": {
								"pageInfo": {"hasNextPage": true, "endCursor": "c1"},
								"nodes": [
									{"login": "mass1", "followers": {"totalCount": 1001}, "following": {"totalCount": 1001}},
									{"login": "edge_equal", "followers": {"totalCount": 1000}, "following": {"totalCount": 1000}},
									{"login": "low_following", "followers": {"totalCount": 5000}, "following": {"totalCount": 200}}
								]
							}
						}
					}
				}`))
				return
			}
			// Wait until page 1's match begins blocking to prove pagination and pruning overlap.
			select {
			case <-firstBlockStarted:
			case <-time.After(3 * time.Second):
				t.Errorf("timed out waiting for pipelined block of page 1 match before page 2 returned")
			}
			_, _ = w.Write([]byte(`{
				"data": {
					"user": {
						"followers": {
							"pageInfo": {"hasNextPage": false, "endCursor": "c2"},
							"nodes": [
								{"login": "mass2", "followers": {"totalCount": 2000}, "following": {"totalCount": 3000}}
							]
						}
					}
				}
			}`))
			return
		}

		cur := inFlightWrites.Add(1)
		for {
			prev := maxWrites.Load()
			if cur <= prev || maxWrites.CompareAndSwap(prev, cur) {
				break
			}
		}
		defer inFlightWrites.Add(-1)

		if r.Method == http.MethodPut && r.URL.Path == "/user/blocks/mass1" {
			select {
			case <-firstBlockStarted:
			default:
				close(firstBlockStarted)
			}
		}

		mu.Lock()
		blockOps = append(blockOps, r.Method+" "+r.URL.Path)
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	client := newTestClient(server, func(_ context.Context, d time.Duration) error {
		mu.Lock()
		slept = append(slept, d)
		mu.Unlock()
		return nil
	})

	cfg := &types.Config{
		UserName:                  "target",
		FollowersThresholdToBlock: 1000,
		FollowingThresholdToBlock: 1000,
	}
	res, err := client.PruneMassFollowers(context.Background(), cfg)
	if err != nil {
		t.Fatalf("PruneMassFollowers failed: %v", err)
	}
	if len(res.Failed) != 0 {
		t.Fatalf("unexpected failures: %v", res.Failed)
	}
	wantBlocked := []string{"mass1", "mass2"}
	if !reflect.DeepEqual(res.Blocked, wantBlocked) {
		t.Fatalf("Blocked = %v, want %v", res.Blocked, wantBlocked)
	}
	wantOps := []string{
		"PUT /user/blocks/mass1",
		"DELETE /user/blocks/mass1",
		"PUT /user/blocks/mass2",
		"DELETE /user/blocks/mass2",
	}
	if !reflect.DeepEqual(blockOps, wantOps) {
		t.Fatalf("blockOps = %v, want %v", blockOps, wantOps)
	}
	if maxWrites.Load() != 1 {
		t.Fatalf("max concurrent mutations = %d, want 1", maxWrites.Load())
	}
	// 4 mutations -> 3 pauses of 1s between them (none before the first PUT).
	wantSlept := []time.Duration{time.Second, time.Second, time.Second}
	if !reflect.DeepEqual(slept, wantSlept) {
		t.Fatalf("slept = %v, want %v", slept, wantSlept)
	}
}

func TestPruneMassFollowersRetriesThrottledUnblock(t *testing.T) {
	var deleteAttempts atomic.Int32
	var slept []time.Duration

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/graphql" {
			_, _ = w.Write([]byte(`{
				"data": {
					"user": {
						"followers": {
							"pageInfo": {"hasNextPage": false, "endCursor": ""},
							"nodes": [
								{"login": "mass1", "followers": {"totalCount": 5000}, "following": {"totalCount": 5000}}
							]
						}
					}
				}
			}`))
			return
		}
		if r.Method == http.MethodDelete && deleteAttempts.Add(1) == 1 {
			w.Header().Set("Retry-After", "4")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"message":"secondary rate limit"}`))
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	client := newTestClient(server, func(_ context.Context, d time.Duration) error {
		slept = append(slept, d)
		return nil
	})
	cfg := &types.Config{
		UserName:                  "target",
		FollowersThresholdToBlock: 1000,
		FollowingThresholdToBlock: 1000,
	}
	res, err := client.PruneMassFollowers(context.Background(), cfg)
	if err != nil {
		t.Fatalf("PruneMassFollowers failed: %v", err)
	}
	if len(res.Failed) != 0 || !reflect.DeepEqual(res.Blocked, []string{"mass1"}) {
		t.Fatalf("unexpected result: blocked=%v failed=%v", res.Blocked, res.Failed)
	}
	if deleteAttempts.Load() != 2 {
		t.Fatalf("deleteAttempts = %d, want 2", deleteAttempts.Load())
	}
	// 1s mutation pace before DELETE, then 4s Retry-After before DELETE retry.
	wantSlept := []time.Duration{time.Second, 4 * time.Second}
	if !reflect.DeepEqual(slept, wantSlept) {
		t.Fatalf("slept = %v, want %v", slept, wantSlept)
	}
}

func TestPruneMassFollowersFailsFastOnPermission403AndContinues(t *testing.T) {
	var mass1Attempts atomic.Int32

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/graphql" {
			_, _ = w.Write([]byte(`{
				"data": {
					"user": {
						"followers": {
							"pageInfo": {"hasNextPage": false, "endCursor": ""},
							"nodes": [
								{"login": "mass1", "followers": {"totalCount": 5000}, "following": {"totalCount": 5000}},
								{"login": "mass2", "followers": {"totalCount": 5000}, "following": {"totalCount": 5000}}
							]
						}
					}
				}
			}`))
			return
		}
		if r.URL.Path == "/user/blocks/mass1" {
			mass1Attempts.Add(1)
			w.Header().Set("X-RateLimit-Remaining", "4999")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"message":"Resource not accessible by personal access token"}`))
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	client := newTestClient(server, nil)
	cfg := &types.Config{
		UserName:                  "target",
		FollowersThresholdToBlock: 1000,
		FollowingThresholdToBlock: 1000,
	}
	res, err := client.PruneMassFollowers(context.Background(), cfg)
	if err != nil {
		t.Fatalf("PruneMassFollowers returned error: %v", err)
	}
	if mass1Attempts.Load() != 1 {
		t.Fatalf("mass1Attempts = %d, want 1 (should not retry permission 403)", mass1Attempts.Load())
	}
	if _, ok := res.Failed["mass1"]; !ok {
		t.Fatalf("expected mass1 in Failed, got %v", res.Failed)
	}
	if !reflect.DeepEqual(res.Blocked, []string{"mass2"}) {
		t.Fatalf("Blocked = %v, want [mass2]", res.Blocked)
	}
}

func TestPruneMassFollowersPaginationErrorFinishesInFlightUnblock(t *testing.T) {
	putStarted := make(chan struct{})
	releasePut := make(chan struct{})
	var (
		mu           sync.Mutex
		ops          []string
		graphqlCalls atomic.Int32
	)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/graphql" {
			if graphqlCalls.Add(1) == 1 {
				_, _ = w.Write([]byte(`{
					"data": {
						"user": {
							"followers": {
								"pageInfo": {"hasNextPage": true, "endCursor": "c1"},
								"nodes": [
									{"login": "mass1", "followers": {"totalCount": 5000}, "following": {"totalCount": 5000}},
									{"login": "mass2", "followers": {"totalCount": 5000}, "following": {"totalCount": 5000}}
								]
							}
						}
					}
				}`))
				return
			}
			// Wait until mass1's PUT is in flight, then fail page 2.
			<-putStarted
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"message":"Bad credentials"}`))
			return
		}
		mu.Lock()
		ops = append(ops, r.Method+" "+r.URL.Path)
		mu.Unlock()
		if r.Method == http.MethodPut && r.URL.Path == "/user/blocks/mass1" {
			close(putStarted)
			<-releasePut
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	// Release mass1's PUT shortly after page 2 fails so we test that DELETE completes and mass2 is skipped.
	go func() {
		<-putStarted
		time.Sleep(50 * time.Millisecond)
		close(releasePut)
	}()

	client := newTestClient(server, nil)
	cfg := &types.Config{
		UserName:                  "target",
		FollowersThresholdToBlock: 1000,
		FollowingThresholdToBlock: 1000,
	}
	res, err := client.PruneMassFollowers(context.Background(), cfg)
	if err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("expected 401 pagination error, got: %v", err)
	}
	wantOps := []string{
		"PUT /user/blocks/mass1",
		"DELETE /user/blocks/mass1",
	}
	if !reflect.DeepEqual(ops, wantOps) {
		t.Fatalf("ops = %v, want %v (in-flight mass1 unblocked, buffered mass2 skipped)", ops, wantOps)
	}
	if !reflect.DeepEqual(res.Blocked, []string{"mass1"}) {
		t.Fatalf("Blocked = %v, want [mass1]", res.Blocked)
	}
}

func TestPruneMassFollowersMissingEndCursor(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{
			"data": {
				"user": {
					"followers": {
						"pageInfo": {"hasNextPage": true, "endCursor": ""},
						"nodes": []
					}
				}
			}
		}`))
	}))
	defer server.Close()

	client := newTestClient(server, nil)
	cfg := &types.Config{
		UserName:                  "target",
		FollowersThresholdToBlock: 1000,
		FollowingThresholdToBlock: 1000,
	}
	_, err := client.PruneMassFollowers(context.Background(), cfg)
	if err == nil || !strings.Contains(err.Error(), "missing endCursor") {
		t.Fatalf("expected missing endCursor error, got: %v", err)
	}
}

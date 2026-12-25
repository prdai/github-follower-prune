package github

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"

	"github.com/prdai/github-follower-prune/internal/types"
)

type PruneResult struct {
	Blocked []string
	Failed  map[string]error
}

func (g *githubClient) PruneMassFollowers(ctx context.Context, config *types.Config) (*PruneResult, error) {
	result := &PruneResult{Failed: map[string]error{}}
	targets := make(chan string, followersPerPage)
	var stop atomic.Bool

	var wg sync.WaitGroup
	wg.Go(func() {
		g.runPruneWorker(ctx, targets, &stop, result)
	})

	listErr := g.streamMassFollowers(ctx, config, targets)
	if listErr != nil {
		// Stop picking up buffered targets without interrupting an in-flight block/unblock pair.
		stop.Store(true)
	}
	close(targets)
	wg.Wait()

	if listErr != nil {
		return result, fmt.Errorf("listing followers of %s: %w", config.UserName, listErr)
	}
	return result, nil
}

func (g *githubClient) streamMassFollowers(ctx context.Context, config *types.Config, targets chan<- string) error {
	cursor := ""
	for {
		page, err := g.getFollowersPage(ctx, config.UserName, cursor)
		if err != nil {
			return err
		}
		for _, user := range page.Users {
			if !shouldPrune(user, config) {
				continue
			}
			select {
			case targets <- user.Login:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		if !page.HasNextPage {
			return nil
		}
		if page.EndCursor == "" {
			return fmt.Errorf("graphql pagination missing endCursor while hasNextPage is true")
		}
		cursor = page.EndCursor
	}
}

func (g *githubClient) runPruneWorker(ctx context.Context, targets <-chan string, stop *atomic.Bool, result *PruneResult) {
	sentMutation := false
	for login := range targets {
		if stop.Load() || ctx.Err() != nil {
			return
		}
		if err := g.pruneFollower(ctx, login, &sentMutation); err != nil {
			result.Failed[login] = err
			continue
		}
		result.Blocked = append(result.Blocked, login)
	}
}

func (g *githubClient) pruneFollower(ctx context.Context, login string, sentMutation *bool) error {
	if err := g.paceMutation(ctx, sentMutation); err != nil {
		return fmt.Errorf("waiting before blocking: %w", err)
	}
	if err := g.BlockGithubUser(ctx, login, blockUserURI); err != nil {
		return fmt.Errorf("blocking: %w", err)
	}
	// Finish unblocking even if ctx was cancelled so a user is not left blocked.
	unblockCtx := context.WithoutCancel(ctx)
	if err := g.paceMutation(unblockCtx, sentMutation); err != nil {
		return fmt.Errorf("waiting before unblocking: %w", err)
	}
	if err := g.BlockGithubUser(unblockCtx, login, unblockUserURI); err != nil {
		return fmt.Errorf("unblocking: %w", err)
	}
	return nil
}

func (g *githubClient) paceMutation(ctx context.Context, sentMutation *bool) error {
	if !*sentMutation {
		*sentMutation = true
		return nil
	}
	return g.sleep(ctx, g.mutationDelay)
}

func shouldPrune(user GithubUser, config *types.Config) bool {
	return user.Followers > config.FollowersThresholdToBlock && user.Following > config.FollowingThresholdToBlock
}

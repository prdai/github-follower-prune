package github

import (
	"context"
	"fmt"
)

const followersPerPage = 100

const followersPageQuery = `query($login: String!, $first: Int!, $after: String) {
  user(login: $login) {
    followers(first: $first, after: $after) {
      pageInfo {
        hasNextPage
        endCursor
      }
      nodes {
        login
        followers {
          totalCount
        }
        following {
          totalCount
        }
      }
    }
  }
}`

type followersPage struct {
	Users       []GithubUser
	EndCursor   string
	HasNextPage bool
}

type followersQueryData struct {
	User *struct {
		Followers struct {
			PageInfo struct {
				HasNextPage bool   `json:"hasNextPage"`
				EndCursor   string `json:"endCursor"`
			} `json:"pageInfo"`
			Nodes []*struct {
				Login     string `json:"login"`
				Followers struct {
					TotalCount int `json:"totalCount"`
				} `json:"followers"`
				Following struct {
					TotalCount int `json:"totalCount"`
				} `json:"following"`
			} `json:"nodes"`
		} `json:"followers"`
	} `json:"user"`
}

func (g *githubClient) getFollowersPage(ctx context.Context, username string, cursor string) (followersPage, error) {
	variables := map[string]any{
		"login": username,
		"first": followersPerPage,
	}
	if cursor != "" {
		variables["after"] = cursor
	}
	var data followersQueryData
	if err := g.doGraphQL(ctx, followersPageQuery, variables, &data); err != nil {
		return followersPage{}, err
	}
	if data.User == nil {
		return followersPage{}, fmt.Errorf("github user %q not found", username)
	}
	nodes := data.User.Followers.Nodes
	users := make([]GithubUser, 0, len(nodes))
	for _, node := range nodes {
		if node == nil || node.Login == "" {
			continue
		}
		users = append(users, GithubUser{
			Login:     node.Login,
			Followers: node.Followers.TotalCount,
			Following: node.Following.TotalCount,
		})
	}
	pageInfo := data.User.Followers.PageInfo
	return followersPage{
		Users:       users,
		EndCursor:   pageInfo.EndCursor,
		HasNextPage: pageInfo.HasNextPage,
	}, nil
}

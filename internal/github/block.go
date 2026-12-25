package github

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
)

var (
	blockUserURI   = GithubBlockURI{Path: "/user/blocks/%s", Method: http.MethodPut}
	unblockUserURI = GithubBlockURI{Path: "/user/blocks/%s", Method: http.MethodDelete}
)

func (g *githubClient) BlockGithubUser(ctx context.Context, username string, uri GithubBlockURI) error {
	endpoint := g.restBaseURL + fmt.Sprintf(uri.Path, url.PathEscape(username))
	return g.do(ctx, uri.Method, endpoint, nil, nil)
}
